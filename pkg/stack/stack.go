// Package stack provides a simple API for spinning up the complete Forge
// network in Go tests using testcontainers-go.
//
// NewTestStack ties a stack to one test, which tears it down when it ends.
// NewStack boots one whose lifetime the caller owns, so a test binary can
// share it across tests and Close it from TestMain.
//
// Example usage:
//
//	func TestUploadFlow(t *testing.T) {
//	    s := stack.NewTestStack(t,
//	        stack.WithPiriImage("my-piri:test"),
//	    )
//
//	    resp, _ := http.Get(s.PiriEndpointN(0) + "/readyz")
//	    assert.Equal(t, 200, resp.StatusCode)
//	}
package stack

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"maps"
	"os"
	osexec "os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/pkg/stdcopy"
	_ "github.com/lib/pq" // postgres driver for wait.ForSQL
	"github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/modules/compose"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fil-forge/smelt/pkg/generate"
	"github.com/fil-forge/smelt/pkg/manifest"
	"github.com/fil-forge/smelt/pkg/snapshot"
	"github.com/fil-forge/smelt/pkg/workspace"
	"gopkg.in/yaml.v3"
)

// Stack represents a running Forge network.
type Stack struct {
	// logf reports progress; fatalf reports an endpoint lookup that failed:
	// the test's Logf and Fatalf under NewTestStack, the WithLogf function
	// and a panic under NewStack, which has no test to fail.
	logf    func(format string, args ...any)
	fatalf  func(format string, args ...any)
	compose compose.ComposeStack
	tempDir string
	cfg     *config
	// projectName is the compose project, stackProjectPrefix plus the
	// sanitized test or NewStack name.
	projectName string
	// The topology this stack was started with. A snapshot brings its own,
	// so the services are not always named hilt and ingot, and there is not
	// always one of each.
	piriNodes []manifest.ResolvedPiriNode
	hilts     []manifest.ResolvedHilt
	ingots    []manifest.ResolvedIngot
}

// T is the part of a test NewTestStack and the image builders use.
// *testing.T and *testing.B satisfy it; taking the interface keeps the
// testing package out of programs that only use NewStack.
type T interface {
	Helper()
	Name() string
	Logf(format string, args ...any)
	Fatalf(format string, args ...any)
	Failed() bool
	Cleanup(func())
}

// NewTestStack creates and starts a complete Forge network for the test t,
// named after it, and tears it down when t ends, writing every container's
// logs to t first if t failed. A stack that fails to start is torn down and
// fails t.
func NewTestStack(t T, opts ...Option) *Stack {
	t.Helper()
	cfg := newConfig(opts)
	stack, err := start(context.Background(), t.Name(), cfg, t.Logf, t.Fatalf)
	if err != nil {
		t.Fatalf("smeltery: failed to create stack: %v", err)
	}
	t.Cleanup(func() {
		// Dump container logs BEFORE teardown so CI has something to
		// look at when a test failed. The subsequent Close removes the
		// containers, and our workflow's post-run log-dump step finds
		// nothing. Going through t.Log routes output into the test's own
		// stream.
		if t.Failed() {
			dumpProjectLogs(t.Logf, stack.projectName)
		}
		if cfg.keepOnFailure && t.Failed() {
			t.Logf("smeltery: keeping stack running due to test failure (tempDir: %s)", stack.tempDir)
			return
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := stack.Close(closeCtx); err != nil {
			t.Logf("smeltery: stack cleanup failed: %v", err)
		}
	})
	return stack
}

// NewStack creates and starts a complete Forge network that lives until Close:
// nothing tears it down when a test ends, so a test binary can share one stack
// across its tests and Close it from TestMain once they have run. name sets
// the compose project (smeltery-<name>), so it must be unique among the stacks
// on the Docker host. Progress goes to the WithLogf function, log.Printf by
// default. A stack that fails to start is torn down before NewStack returns,
// after its containers' logs are written, unless WithKeepOnFailure is set.
//
// The endpoint accessors (IngotEndpoint and the like) panic when a lookup
// fails, since there is no test to fail.
func NewStack(ctx context.Context, name string, opts ...Option) (*Stack, error) {
	cfg := newConfig(opts)
	logf := cfg.logf
	if logf == nil {
		logf = log.Printf
	}
	return start(ctx, name, cfg, logf, func(format string, args ...any) {
		panic(fmt.Sprintf(format, args...))
	})
}

func newConfig(opts []Option) *config {
	cfg := defaultConfig()
	for _, opt := range opts {
		opt(cfg)
	}
	return cfg
}

// start boots the stack NewTestStack and NewStack return. On failure it writes the
// containers' logs and tears the stack down (or keeps it, under
// WithKeepOnFailure) before returning the error.
func start(ctx context.Context, name string, cfg *config, logf, fatalf func(string, ...any)) (*Stack, error) {
	// 1. Extract embedded files to a temp directory, which Close removes.
	tempDir, err := os.MkdirTemp("", "smeltery-")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	// Until the Stack exists, a failure removes the temp dir here; after,
	// Close (or fail) owns it.
	ownsTempDir := true
	defer func() {
		if ownsTempDir {
			_ = os.RemoveAll(tempDir)
		}
	}()
	if err := extractFiles(tempDir); err != nil {
		return nil, fmt.Errorf("extract files: %w", err)
	}

	// If the caller picked an embedded snapshot, materialize it on disk
	// so the rest of the flow can treat it like any path-based snapshot.
	// Prefer this path over WithSnapshot for external consumers — they
	// don't have smelt's snapshots/ dir in their checkout, but the
	// embedded FS travels with the Go import.
	if cfg.embeddedSnapshotName != "" {
		if cfg.snapshotPath != "" {
			return nil, fmt.Errorf("WithEmbeddedSnapshot and WithSnapshot are mutually exclusive")
		}
		extracted, err := extractEmbeddedSnapshot(cfg.embeddedSnapshotName, tempDir)
		if err != nil {
			return nil, err
		}
		cfg.snapshotPath = extracted
	}

	// 2. Determine topology and stage filesystem state (keys/proofs/chain)
	//    either from a snapshot or by generating fresh.
	var resolvedNodes []manifest.ResolvedPiriNode
	// A cold boot runs the default single network, so its services keep the
	// names and ports this package waits on below. A snapshot brings its own,
	// read from the manifest it was saved with.
	resolvedHilts, resolvedIngots := manifest.DefaultNetworks()
	var snapDesc *snapshot.Descriptor
	var snapDir string
	composeDir := filepath.Join(tempDir, "generated", "compose")
	if err := os.MkdirAll(composeDir, 0755); err != nil {
		return nil, fmt.Errorf("create compose dir: %w", err)
	}

	if cfg.snapshotPath != "" {
		if err := validateSnapshotOptions(cfg); err != nil {
			return nil, err
		}
		snapDir, err = resolveSnapshotDir(cfg.snapshotPath)
		if err != nil {
			return nil, err
		}
		resolvedNodes, resolvedHilts, resolvedIngots, err = loadSnapshotTopology(snapDir)
		if err != nil {
			return nil, err
		}
		snapDesc, err = snapshot.LoadFiles(ctx, snapDir, snapshot.LoadFilesPaths{
			KeysDir:    filepath.Join(tempDir, "generated", "keys"),
			ProofsDir:  filepath.Join(tempDir, "generated", "proofs"),
			ScratchDir: filepath.Join(tempDir, "generated", "snapshot-scratch"),
		})
		if err != nil {
			return nil, fmt.Errorf("load snapshot files: %w", err)
		}
		// Fill in keys for services added since the snapshot was captured
		// (force=false keeps every restored key, preserving registered
		// identities). Without this, compose bind-mounts a nonexistent key
		// file and Docker materializes it as an empty directory — e.g. a
		// pre-ingot snapshot leaves ingot crashlooping on
		// "reading agent key /keys/ingot.pem: is a directory".
		if err := generate.GenerateKeys(filepath.Join(tempDir, "generated", "keys"), resolvedNodes, resolvedHilts, resolvedIngots, false); err != nil {
			return nil, fmt.Errorf("generate missing keys: %w", err)
		}
		logf("smeltery: booting from snapshot %s (%d piri node(s), %d volume(s))",
			snapDir, len(resolvedNodes), len(snapDesc.Volumes))
	} else {
		resolvedNodes = cfg.resolveNodes()
		resolvedIngots[0].Stripe = cfg.ingotStripe
		if err := manifest.AssertStripesFit(resolvedIngots, resolvedNodes); err != nil {
			return nil, err
		}
		keysDir := filepath.Join(tempDir, "generated", "keys")
		if err := generate.GenerateKeys(keysDir, resolvedNodes, resolvedHilts, resolvedIngots, false); err != nil {
			return nil, fmt.Errorf("generate keys: %w", err)
		}
		if err := generateProofs(tempDir, resolvedNodes, resolvedHilts, resolvedIngots); err != nil {
			return nil, fmt.Errorf("generate proofs: %w", err)
		}
		// Cold-boot: compose bind-mounts blockchain state from
		// generated/snapshot-scratch/. Seed scratch from the embedded
		// post-deploy baseline so the bind-mount source exists as a file
		// (not an auto-created root-owned dir) before compose.Up.
		if err := seedBaselineState(tempDir); err != nil {
			return nil, fmt.Errorf("seed baseline state: %w", err)
		}
	}

	// Generate piri compose YAML — driven by whichever topology we resolved
	// above (from the snapshot's smelt.yml or from WithPiri* options).
	piriYAML, err := generate.GeneratePiriCompose(resolvedNodes)
	if err != nil {
		return nil, fmt.Errorf("generate piri compose: %w", err)
	}
	if err := os.WriteFile(filepath.Join(composeDir, "piri.yml"), piriYAML, 0644); err != nil {
		return nil, fmt.Errorf("write piri compose: %w", err)
	}

	// The hilt and ingot compose files, their per-instance configs and each
	// vault's server config. The SDK always runs the default single network,
	// so the services come out named hilt and ingot, on the ports and DIDs
	// the rest of this package waits on.
	if _, _, err := generate.GenerateNetworks(tempDir, resolvedHilts, resolvedIngots, resolvedNodes); err != nil {
		return nil, fmt.Errorf("generate networks: %w", err)
	}

	// 4. Build environment passed to compose. Starts with image overrides
	//    and then fills in the SMELT_* vars that the compose files'
	//    `${VAR:-default}` port mappings and network `external:` flag read
	//    from. This is how pkg/stack flips the stack into "test mode"
	//    without editing YAML at runtime:
	//      - every host-side port binding becomes ephemeral (Docker assigns
	//        a random port per stack, so parallel tests don't collide on
	//        fixed 15XXX numbers)
	//      - the forge-network declaration becomes non-external, so each
	//        stack gets its own project-scoped network instead of all
	//        sharing the one `make up` bridge
	//      - sprue's public_url is overridden to the in-network hostname
	//        so validation emails embed a URL the ExecDoer-based clicker
	//        can reach
	env := cfg.buildEnv()
	for k, v := range testModeEnv(resolvedNodes, resolvedHilts, resolvedIngots) {
		env[k] = v
	}

	// 5. Prepare compose files (main + any overrides)
	composePath := filepath.Join(tempDir, "compose.yml")
	composeFiles := []string{composePath}

	// Binary injection: build any workspace-selected services and/or use
	// explicitly-provided binaries, then mount them over the published images.
	overridePath, err := maybeBinaryOverride(logf, tempDir, cfg, resolvedNodes, resolvedHilts, resolvedIngots)
	if err != nil {
		return nil, err
	}
	if overridePath != "" {
		composeFiles = append(composeFiles, overridePath)
	}
	envPath, err := maybeEnvOverride(logf, tempDir, cfg, instances(resolvedNodes, resolvedHilts, resolvedIngots))
	if err != nil {
		return nil, err
	}
	if envPath != "" {
		composeFiles = append(composeFiles, envPath)
	}

	// 7. Create compose stack with optional profiles. The project name is
	// deterministic per test (or Start name) so we know volume names in
	// advance — required for snapshot-based restore to populate volumes
	// BEFORE compose.Up.
	projectName := stackProjectPrefix + sanitizeTestName(name)
	composeOpts := []compose.ComposeStackOption{
		compose.StackIdentifier(projectName),
		compose.WithStackFiles(composeFiles...),
	}

	composeStack, err := compose.NewDockerComposeWith(composeOpts...)
	if err != nil {
		return nil, fmt.Errorf("create compose: %w", err)
	}

	stack := &Stack{
		logf:        logf,
		fatalf:      fatalf,
		compose:     composeStack,
		tempDir:     tempDir,
		cfg:         cfg,
		projectName: projectName,
		piriNodes:   resolvedNodes,
		hilts:       resolvedHilts,
		ingots:      resolvedIngots,
	}
	ownsTempDir = false

	// From here a failure may leave a half-started stack (e.g. a container
	// healthcheck timed out), which still needs tearing down — otherwise it
	// leaks containers into the developer's Docker. Its logs go out first,
	// while the containers still exist.
	fail := func(err error) (*Stack, error) {
		dumpProjectLogs(logf, projectName)
		if cfg.keepOnFailure {
			logf("smeltery: keeping stack running after a failed start (tempDir: %s)", tempDir)
			return nil, err
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if cerr := stack.Close(closeCtx); cerr != nil {
			logf("smeltery: stack cleanup failed: %v", cerr)
		}
		return nil, err
	}

	// 7b. If restoring from snapshot, pre-populate docker volumes so they
	// exist with the expected labels and content before compose.Up.
	if snapDesc != nil {
		volsSrc := filepath.Join(snapDir, "volumes")
		for _, v := range snapDesc.Volumes {
			if err := snapshot.RestoreVolume(ctx, projectName, v, volsSrc); err != nil {
				return fail(fmt.Errorf("restore volume %s: %w", v, err))
			}
		}
	}

	// 8. Start with wait strategies
	startCtx := ctx
	if cfg.timeout > 0 {
		var cancel context.CancelFunc
		startCtx, cancel = context.WithTimeout(ctx, cfg.timeout)
		defer cancel()
	}

	// Build wait strategies for core services
	waitStack := composeStack.
		WithEnv(env).
		WaitForService("blockchain", wait.ForListeningPort("8545/tcp").WithStartupTimeout(2*time.Minute)).
		WaitForService("upload", wait.ForHTTP("/health").WithPort("80/tcp").WithStartupTimeout(2*time.Minute)).
		WaitForService("indexer", wait.ForHTTP("/").WithPort("80/tcp").WithStartupTimeout(2*time.Minute)).
		WaitForService("delegator", wait.ForHTTP("/healthcheck").WithPort("80/tcp").WithStartupTimeout(2*time.Minute)).
		WaitForService("email", wait.ForHTTP("/api/server").WithPort("80/tcp").WithStartupTimeout(2*time.Minute)).
		WaitForService("plc", wait.ForHTTP("/_health").WithPort("3000/tcp").WithStartupTimeout(2*time.Minute)).
		WaitForService("swarf", wait.ForHTTP("/health").WithPort("80/tcp").WithStartupTimeout(2*time.Minute))

	// Every network the topology resolved to, not just the leading pair: a
	// snapshot may carry several, and one left unwaited could still be
	// crash-looping when a test starts using the stack.
	for _, h := range resolvedHilts {
		waitStack = waitStack.WaitForService(h.Name,
			wait.ForHTTP("/health").WithPort("80/tcp").WithStartupTimeout(2*time.Minute))
	}
	for _, g := range resolvedIngots {
		waitStack = waitStack.WaitForService(g.Name,
			wait.ForHTTP("/health").WithPort("80/tcp").WithStartupTimeout(2*time.Minute))
	}

	// Wait for all piri nodes
	for _, node := range resolvedNodes {
		waitStack = waitStack.WaitForService(node.Name,
			wait.ForHTTP("/readyz").WithPort("3000/tcp").WithStartupTimeout(3*time.Minute))
	}

	// Wherever Up fails (container healthcheck, wait timeout, docker
	// daemon hiccup), fail tears the half-started stack down.
	if err := waitStack.Up(startCtx, compose.Wait(true)); err != nil {
		return fail(fmt.Errorf("start stack: %w", err))
	}

	return stack, nil
}

// Logs returns the logs for a service.
func (s *Stack) Logs(ctx context.Context, service string) (string, error) {
	container, err := s.compose.ServiceContainer(ctx, service)
	if err != nil {
		return "", fmt.Errorf("get container for %s: %w", service, err)
	}

	logs, err := container.Logs(ctx)
	if err != nil {
		return "", fmt.Errorf("get logs for %s: %w", service, err)
	}
	defer logs.Close()

	// Read all logs
	buf := make([]byte, 0, 1024*1024) // 1MB buffer
	tmp := make([]byte, 4096)
	for {
		n, err := logs.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			break
		}
	}

	return string(buf), nil
}

// Exec executes a command inside a service container and returns stdout and stderr separately.
func (s *Stack) Exec(ctx context.Context, service string, args ...string) (stdout, stderr string, err error) {
	container, err := s.compose.ServiceContainer(ctx, service)
	if err != nil {
		return "", "", fmt.Errorf("get container for %s: %w", service, err)
	}

	exitCode, reader, err := container.Exec(ctx, args, exec.WithUser("root"))
	if err != nil {
		return "", "", fmt.Errorf("exec command: %w", err)
	}

	// Demultiplex stdout and stderr from Docker's multiplexed stream
	var stdoutBuf, stderrBuf bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdoutBuf, &stderrBuf, reader); err != nil {
		return "", "", fmt.Errorf("read output: %w", err)
	}

	stdout = stdoutBuf.String()
	stderr = stderrBuf.String()

	if exitCode != 0 {
		return stdout, stderr, fmt.Errorf("command failed with exit code %d: stdout=%s stderr=%s", exitCode, stdout, stderr)
	}

	return stdout, stderr, nil
}

// Close shuts down the stack, removing its containers, volumes and temp
// directory. NewTestStack's stacks call it when their test ends; a NewStack
// stack's owner must call it.
func (s *Stack) Close(ctx context.Context) error {
	if s.compose == nil {
		return nil
	}
	err := s.compose.Down(ctx,
		compose.RemoveOrphans(true),
		compose.RemoveVolumes(true),
	)
	// Blockchain's SIGTERM trap writes the /output scratch files as root.
	// Without this chown, removing the temp dir hits unlinkat EPERM and
	// leaks it on disk. Best-effort — a cleanup failure here isn't worth
	// failing the test over.
	s.chownScratchToHostUser(ctx)
	if rerr := os.RemoveAll(s.tempDir); rerr != nil {
		s.logf("smeltery: removing %s: %v", s.tempDir, rerr)
	}
	return err
}

// DumpLogs writes each container's state and its last 200 log lines to the
// stack's log function. NewTestStack does this when its test fails; the owner
// of a NewStack stack calls it when the tests using the stack fail, before
// Close removes the containers.
func (s *Stack) DumpLogs() {
	dumpProjectLogs(s.logf, s.projectName)
}

// chownScratchToHostUser runs a busybox container as root to chown the
// scratch dir contents back to the host user, so Close can remove the temp
// dir. Docker bind mounts preserve host
// UID/GID, so chown inside the container changes the host file's owner.
func (s *Stack) chownScratchToHostUser(ctx context.Context) {
	scratchDir := filepath.Join(s.tempDir, "generated", "snapshot-scratch")
	if _, err := os.Stat(scratchDir); err != nil {
		return
	}
	u, err := user.Current()
	if err != nil {
		return
	}
	cmd := osexec.CommandContext(ctx, "docker", "run", "--rm", "-u", "0:0",
		"-v", fmt.Sprintf("%s:/s", scratchDir),
		"busybox", "chown", "-R", u.Uid+":"+u.Gid, "/s",
	)
	_ = cmd.Run()
}

// PiriEndpointN returns the HTTP endpoint for the Nth piri node.
func (s *Stack) PiriEndpointN(index int) string {
	name := fmt.Sprintf("piri-%d", index)
	container, err := s.compose.ServiceContainer(context.Background(), name)
	if err != nil {
		s.fatalf("get %s container: %v", name, err)
	}
	host, err := container.Host(context.Background())
	if err != nil {
		s.fatalf("get %s host: %v", name, err)
	}
	port, err := container.MappedPort(context.Background(), "3000/tcp")
	if err != nil {
		s.fatalf("get %s port: %v", name, err)
	}
	return fmt.Sprintf("http://%s:%s", host, port.Port())
}

// PiriCount returns the number of piri nodes in the stack.
func (s *Stack) PiriCount() int {
	return len(s.piriNodes)
}

// EmailEndpoint returns the HTTP API endpoint for the email service.
func (s *Stack) EmailEndpoint() string {
	container, err := s.compose.ServiceContainer(context.Background(), "email")
	if err != nil {
		s.fatalf("getting email container: %v", err)
	}
	host, err := container.Host(context.Background())
	if err != nil {
		s.fatalf("getting email host: %v", err)
	}
	port, err := container.MappedPort(context.Background(), "80/tcp")
	if err != nil {
		s.fatalf("getting email port: %v", err)
	}
	return fmt.Sprintf("http://%s:%s", host, port.Port())
}

// IngotEndpoint returns the host S3 endpoint for the leading ingot gateway
// (container port 80, the did:web convention). A stack of several gateways
// has this one serve the first region; the rest are reached by name.
// The host is normalized to
// 127.0.0.1 rather than
// "localhost": the AWS SDK uses virtual-host-style addressing
// (bucket.host) for a hostname endpoint but path-style for an IP, and
// ingot's versitygw front end is path-style — a hostname endpoint yields
// 405 MethodNotAllowed on CreateBucket.
func (s *Stack) IngotEndpoint() string {
	name := s.ingots[0].Name
	container, err := s.compose.ServiceContainer(context.Background(), name)
	if err != nil {
		s.fatalf("getting %s container: %v", name, err)
	}
	host, err := container.Host(context.Background())
	if err != nil {
		s.fatalf("getting %s host: %v", name, err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	port, err := container.MappedPort(context.Background(), "80/tcp")
	if err != nil {
		s.fatalf("getting %s port: %v", name, err)
	}
	return fmt.Sprintf("http://%s:%s", host, port.Port())
}

// SwarfEndpoint returns the HTTP endpoint for the swarf revocation service.
func (s *Stack) SwarfEndpoint() string {
	container, err := s.compose.ServiceContainer(context.Background(), "swarf")
	if err != nil {
		s.fatalf("getting swarf container: %v", err)
	}
	host, err := container.Host(context.Background())
	if err != nil {
		s.fatalf("getting swarf host: %v", err)
	}
	port, err := container.MappedPort(context.Background(), "80/tcp")
	if err != nil {
		s.fatalf("getting swarf port: %v", err)
	}
	return fmt.Sprintf("http://%s:%s", host, port.Port())
}

// HiltEndpoint returns the HTTP endpoint for the leading hilt
// tenant-management service — both its partner REST API and its UCAN RPC
// listener share container port 80. A stack of several hilts has this one
// hold the leading gateway's tenants; the rest are reached by name.
func (s *Stack) HiltEndpoint() string {
	name := s.hilts[0].Name
	container, err := s.compose.ServiceContainer(context.Background(), name)
	if err != nil {
		s.fatalf("getting %s container: %v", name, err)
	}
	host, err := container.Host(context.Background())
	if err != nil {
		s.fatalf("getting %s host: %v", name, err)
	}
	port, err := container.MappedPort(context.Background(), "80/tcp")
	if err != nil {
		s.fatalf("getting %s port: %v", name, err)
	}
	return fmt.Sprintf("http://%s:%s", host, port.Port())
}

// defaultHiltPartnerKey mirrors the compose default in
// the generated hilt compose: HILT_AUTH_PARTNER_KEY=${HILT_PARTNER_KEY:-dev-partner-key}.
const defaultHiltPartnerKey = "dev-partner-key"

// HiltPartnerKey returns the pre-shared bearer key hilt's Tenant API
// expects on partner requests. It resolves the same way the compose file
// does: the HILT_PARTNER_KEY env var when set, otherwise the local-dev
// default. This is a local-dev fixture value, not a production secret.
func (s *Stack) HiltPartnerKey() string {
	if key := os.Getenv("HILT_PARTNER_KEY"); key != "" {
		return key
	}
	return defaultHiltPartnerKey
}

// maybeBinaryOverride builds workspace-selected service binaries (when enabled)
// and writes a compose override mounting them — plus any explicitly-provided
// binaries (WithServiceBinary / WithPiriBinary) — over the published images.
// Returns "" when there are no binaries to inject.
func maybeBinaryOverride(logf func(string, ...any), tempDir string, cfg *config, nodes []manifest.ResolvedPiriNode, hilts []manifest.ResolvedHilt, ingots []manifest.ResolvedIngot) (string, error) {
	bins := map[string]string{}

	if cfg.workspaceBinaries {
		root, services, err := workspace.Detect()
		if err != nil {
			return "", fmt.Errorf("workspace binaries: %w", err)
		}
		for _, svc := range services {
			path, err := workspace.BuildBinary(root, svc, tempDir)
			if err != nil {
				return "", fmt.Errorf("workspace binaries: %w", err)
			}
			bins[svc] = path
			logf("smeltery: built %s from local source (%s)", svc, path)
		}
	}

	// Explicit binaries win over workspace-built ones.
	for svc, path := range cfg.serviceBinaries {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(abs); err != nil {
			return "", fmt.Errorf("%s binary not found at %s: %w", svc, abs, err)
		}
		bins[svc] = abs
		logf("smeltery: mounting %s binary from %s", svc, abs)
	}

	configs := map[string]string{}
	for svc, path := range cfg.serviceConfigs {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(abs); err != nil {
			return "", fmt.Errorf("%s config not found at %s: %w", svc, abs, err)
		}
		configs[svc] = abs
		logf("smeltery: mounting %s config from %s", svc, abs)
	}

	if len(bins) == 0 && len(configs) == 0 {
		return "", nil
	}

	data, err := workspace.RenderOverride(bins, configs, instances(nodes, hilts, ingots))
	if err != nil {
		return "", err
	}
	overridePath := filepath.Join(tempDir, "compose.override.yml")
	if err := os.WriteFile(overridePath, data, 0644); err != nil {
		return "", fmt.Errorf("write binary override: %w", err)
	}
	return overridePath, nil
}

// composeServices returns the names of the services the root compose file
// declares, its own and those of the files it includes, at any depth. An
// include's path is relative to the file that includes it.
func composeServices(root string) (map[string]bool, error) {
	known := map[string]bool{}
	var read func(path string) error
	read = func(path string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var f struct {
			Include []struct {
				Path string `yaml:"path"`
			} `yaml:"include"`
			Services map[string]yaml.Node `yaml:"services"`
		}
		if err := yaml.Unmarshal(data, &f); err != nil {
			return fmt.Errorf("parsing %s: %w", path, err)
		}
		for name := range f.Services {
			known[name] = true
		}
		for _, inc := range f.Include {
			if err := read(filepath.Join(filepath.Dir(path), inc.Path)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := read(root); err != nil {
		return nil, err
	}
	return known, nil
}

// instances names every instance the manifest declares, so an override
// reaches the whole stack rather than its leading hilt and gateway.
func instances(nodes []manifest.ResolvedPiriNode, hilts []manifest.ResolvedHilt, ingots []manifest.ResolvedIngot) workspace.Instances {
	inst := workspace.Instances{
		Piri:   make([]string, len(nodes)),
		Hilts:  make([]string, len(hilts)),
		Ingots: make([]string, len(ingots)),
	}
	for i, n := range nodes {
		inst.Piri[i] = n.Name
	}
	for i, h := range hilts {
		inst.Hilts[i] = h.Name
	}
	for i, g := range ingots {
		inst.Ingots[i] = g.Name
	}
	return inst
}

// maybeEnvOverride writes a compose override setting the environment
// variables given with WithServiceEnv. Returns "" when there are none.
func maybeEnvOverride(logf func(string, ...any), tempDir string, cfg *config, inst workspace.Instances) (string, error) {
	if len(cfg.serviceEnv) == 0 {
		return "", nil
	}
	known, err := composeServices(filepath.Join(tempDir, "compose.yml"))
	if err != nil {
		return "", fmt.Errorf("listing the compose services: %w", err)
	}
	data, err := workspace.RenderEnvOverride(cfg.serviceEnv, inst, known)
	if err != nil {
		return "", err
	}
	for svc, vars := range cfg.serviceEnv {
		names := slices.Sorted(maps.Keys(vars))
		logf("smeltery: setting %s environment: %s", svc, strings.Join(names, ", "))
	}
	path := filepath.Join(tempDir, "compose.env.yml")
	if err := os.WriteFile(path, data, 0644); err != nil {
		return "", fmt.Errorf("write env override: %w", err)
	}
	return path, nil
}

// sanitizeTestName converts a test name to a valid Docker Compose project name
// (lowercase alphanumeric, hyphens, underscores, must start with letter/number)
func sanitizeTestName(name string) string {
	result := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		// Convert uppercase to lowercase
		if c >= 'A' && c <= 'Z' {
			c = c + 32 // ASCII lowercase conversion
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			result = append(result, c)
		} else {
			result = append(result, '-')
		}
	}
	return string(result)
}
