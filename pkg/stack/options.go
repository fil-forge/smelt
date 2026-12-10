package stack

import (
	"fmt"
	"maps"
	"time"

	"github.com/fil-forge/smelt/pkg/manifest"
)

// PiriNodeConfig configures a single piri node in the test stack.
type PiriNodeConfig struct {
	Postgres bool // Use PostgreSQL for this node
	S3       bool // Use S3 for this node
}

// config holds the configuration for a Stack.
type config struct {
	// Image overrides
	piriImage       string
	guppyImage      string
	indexerImage    string
	delegatorImage  string
	uploadImage     string
	hiltImage       string
	signerImage     string
	blockchainImage string
	ipniImage       string
	ingotImage      string
	swarfImage      string

	// Binary injection: bind-mount host-built binaries over the published
	// images instead of rebuilding the image. serviceBinaries holds explicit
	// prebuilt binaries keyed by smelt service name; workspaceBinaries enables
	// auto-detect-and-build of services from the active go.work use-list.
	serviceBinaries   map[string]string
	workspaceBinaries bool

	// Config injection: bind-mount test-provided config files over a service's
	// in-container config path, keyed by smelt service name.
	serviceConfigs map[string]string

	// Environment injection: variables set on a service's containers over
	// the base compose's, keyed by smelt service name and then by variable.
	serviceEnv map[string]map[string]string

	// Piri node topology. When nil, a single default node is used.
	piriNodes []PiriNodeConfig
	// failureDomains gives each piri node its own enclosure.
	failureDomains bool
	// ingotStripe is the ingot's erasure coding scheme; nil stores plain blobs.
	ingotStripe *manifest.StripeSpec

	// Snapshot restore. When set, the stack boots from a saved snapshot's
	// keys/proofs/chain-state/volumes, skipping contract deploy and piri
	// registration. Topology comes from the snapshot's embedded smelt.yml;
	// WithPiriCount / WithPiriNodes are rejected when this is set.
	// Exactly one of snapshotPath / embeddedSnapshotName may be set.
	snapshotPath         string
	embeddedSnapshotName string

	// Stack configuration
	timeout       time.Duration
	keepOnFailure bool

	// logf receives a NewStack stack's progress lines; nil is log.Printf.
	// NewTestStack's go to its test.
	logf func(format string, args ...any)
}

func defaultConfig() *config {
	return &config{
		timeout: 5 * time.Minute, // Default 5 minute timeout for stack startup
	}
}

// buildEnv returns the environment variables for docker-compose.
func (c *config) buildEnv() map[string]string {
	env := make(map[string]string)

	if c.piriImage != "" {
		env["PIRI_IMAGE"] = c.piriImage
	}
	if c.guppyImage != "" {
		env["GUPPY_IMAGE"] = c.guppyImage
	}
	if c.indexerImage != "" {
		env["INDEXER_IMAGE"] = c.indexerImage
	}
	if c.delegatorImage != "" {
		env["DELEGATOR_IMAGE"] = c.delegatorImage
	}
	if c.uploadImage != "" {
		env["UPLOAD_IMAGE"] = c.uploadImage
	}
	if c.hiltImage != "" {
		env["HILT_IMAGE"] = c.hiltImage
	}
	if c.signerImage != "" {
		env["SIGNER_IMAGE"] = c.signerImage
	}
	if c.blockchainImage != "" {
		env["BLOCKCHAIN_IMAGE"] = c.blockchainImage
	}
	if c.ipniImage != "" {
		env["IPNI_IMAGE"] = c.ipniImage
	}
	if c.ingotImage != "" {
		env["INGOT_IMAGE"] = c.ingotImage
	}
	if c.swarfImage != "" {
		env["SWARF_IMAGE"] = c.swarfImage
	}

	return env
}

// resolveNodes resolves the piri node configuration into manifest.ResolvedPiriNode list.
func (c *config) resolveNodes() []manifest.ResolvedPiriNode {
	nodes := c.piriNodes
	if nodes == nil {
		nodes = []PiriNodeConfig{{}}
	}

	resolved := make([]manifest.ResolvedPiriNode, len(nodes))
	for i, n := range nodes {
		db := manifest.DBSQLite
		if n.Postgres {
			db = manifest.DBPostgres
		}
		blob := manifest.BlobFS
		if n.S3 {
			blob = manifest.BlobS3
		}
		resolved[i] = manifest.ResolvedPiriNode{
			Name:  fmt.Sprintf("piri-%d", i),
			Index: i,
			Storage: manifest.StorageSpec{
				DB:   db,
				Blob: blob,
			},
		}
		if c.failureDomains {
			resolved[i].Path = manifest.EnclosurePath(i)
		}
	}
	return resolved
}

// Option configures a Stack.
type Option func(*config)

// WithPiriImage sets the piri container image.
func WithPiriImage(image string) Option {
	return func(c *config) {
		c.piriImage = image
	}
}

// WithServiceBinary mounts a prebuilt binary over a service's binary in the
// container, replacing the image's copy without rebuilding the image. The
// binary must be a static Linux build for the Docker engine's architecture
// (see workspace.TargetArch). service is a smelt service name
// (piri, upload, signing-service, indexer, delegator, guppy).
//
// For building from a local checkout via the Go workspace, prefer
// WithWorkspaceBinaries; this option is the explicit, prebuilt-binary escape
// hatch.
func WithServiceBinary(service, path string) Option {
	return func(c *config) {
		if c.serviceBinaries == nil {
			c.serviceBinaries = map[string]string{}
		}
		c.serviceBinaries[service] = path
	}
}

// WithPiriBinary mounts a local piri binary into the piri container(s),
// replacing the image's binary for fast iteration. The binary must be compiled
// for Linux on the Docker engine's architecture. Equivalent to
// WithServiceBinary("piri", path).
func WithPiriBinary(path string) Option {
	return WithServiceBinary("piri", path)
}

// WithServiceConfig mounts a test-provided config file over a service's
// in-container config path (e.g. ingot's /etc/ingot/config.yaml), replacing
// the default that ships with smelt's system definition. This lets a service
// repo's e2e tests exercise config changes without a smelt release. Only
// services with a registered config path support this (see pkg/workspace);
// the stack fails to start for others.
//
// Hilt and swarf take their settings from environment variables in smelt's
// compose, and an environment variable wins over the config file, so a file
// mounted for either changes only the settings the compose does not set. Use
// WithServiceEnv to change one it does.
func WithServiceConfig(service, path string) Option {
	return func(c *config) {
		if c.serviceConfigs == nil {
			c.serviceConfigs = map[string]string{}
		}
		c.serviceConfigs[service] = path
	}
}

// WithServiceEnv sets environment variables on a service's containers,
// replacing the value smelt's compose gives a variable it already sets. It
// reaches every instance of the service: each piri node, each gateway and
// each hilt server (not a hilt's registrar, which runs the CLI). Any other
// compose service is named as it appears in the compose. Repeated calls for
// one service add to its variables, a later value winning.
//
// Example:
//
//	stack.WithServiceEnv("hilt", map[string]string{"HILT_LOG_LEVEL": "debug"})
func WithServiceEnv(service string, vars map[string]string) Option {
	return func(c *config) {
		if c.serviceEnv == nil {
			c.serviceEnv = map[string]map[string]string{}
		}
		if c.serviceEnv[service] == nil {
			c.serviceEnv[service] = map[string]string{}
		}
		maps.Copy(c.serviceEnv[service], vars)
	}
}

// WithWorkspaceBinaries builds every service selected by the active Go
// workspace (go.work) from local sibling source and mounts the resulting
// binaries over the published images. Selection follows the use-list: a service
// is built when its module is listed; if libforge is listed, all services are
// rebuilt. Requires an active go.work (see pkg/workspace).
//
// Example:
//
//	s := stack.NewTestStack(t, stack.WithWorkspaceBinaries())
func WithWorkspaceBinaries() Option {
	return func(c *config) {
		c.workspaceBinaries = true
	}
}

// WithGuppyImage sets the guppy container image.
func WithGuppyImage(image string) Option {
	return func(c *config) {
		c.guppyImage = image
	}
}

// WithIndexerImage sets the indexer container image.
func WithIndexerImage(image string) Option {
	return func(c *config) {
		c.indexerImage = image
	}
}

// WithDelegatorImage sets the delegator container image.
func WithDelegatorImage(image string) Option {
	return func(c *config) {
		c.delegatorImage = image
	}
}

// WithUploadImage sets the upload service container image.
func WithUploadImage(image string) Option {
	return func(c *config) {
		c.uploadImage = image
	}
}

// WithHiltImage sets the hilt (tenant management) container image.
func WithHiltImage(image string) Option {
	return func(c *config) {
		c.hiltImage = image
	}
}

// WithSignerImage sets the signing service container image.
func WithSignerImage(image string) Option {
	return func(c *config) {
		c.signerImage = image
	}
}

// WithBlockchainImage sets the blockchain (Anvil) container image.
func WithBlockchainImage(image string) Option {
	return func(c *config) {
		c.blockchainImage = image
	}
}

// WithIPNIImage sets the IPNI container image.
func WithIPNIImage(image string) Option {
	return func(c *config) {
		c.ipniImage = image
	}
}

// WithIngotImage sets the ingot container image.
func WithIngotImage(image string) Option {
	return func(c *config) {
		c.ingotImage = image
	}
}

// WithSwarfImage sets the swarf (UCAN revocation) container image.
func WithSwarfImage(image string) Option {
	return func(c *config) {
		c.swarfImage = image
	}
}

// WithTimeout sets the maximum time to wait for the stack to start.
func WithTimeout(d time.Duration) Option {
	return func(c *config) {
		c.timeout = d
	}
}

// WithKeepOnFailure prevents cleanup when a test fails, useful for debugging.
func WithKeepOnFailure() Option {
	return func(c *config) {
		c.keepOnFailure = true
	}
}

// WithLogf sends a NewStack stack's progress lines (and, on a failed start,
// its containers' logs) to logf instead of log.Printf. NewTestStack ignores
// it: its lines go to the test.
func WithLogf(logf func(format string, args ...any)) Option {
	return func(c *config) {
		c.logf = logf
	}
}

// WithPiriCount configures N identical piri nodes with default storage settings.
//
// Example:
//
//	s := stack.NewTestStack(t, stack.WithPiriCount(3))
func WithPiriCount(n int) Option {
	return func(c *config) {
		c.piriNodes = make([]PiriNodeConfig, n)
	}
}

// WithPiriNodes configures specific piri nodes with individual settings.
//
// Example:
//
//	s := stack.NewTestStack(t, stack.WithPiriNodes(
//	    stack.PiriNodeConfig{Postgres: true, S3: true},
//	    stack.PiriNodeConfig{},
//	))
func WithPiriNodes(nodes ...PiriNodeConfig) Option {
	return func(c *config) {
		c.piriNodes = nodes
	}
}

// WithFailureDomains gives each piri node its own enclosure, as smelt.yml's
// piri.failure_domains does, so the routing policy spreads a stripe's pieces
// one per node. A stripe needs as many nodes as it has pieces.
//
// Example:
//
//	s := stack.NewTestStack(t, stack.WithPiriCount(3), stack.WithFailureDomains())
func WithFailureDomains() Option {
	return func(c *config) {
		c.failureDomains = true
	}
}

// WithIngotStripe makes the ingot store each body as Reed-Solomon stripes of
// k data and m parity pieces, as an ingot's stripe field in smelt.yml does.
// The stack needs WithFailureDomains and a piri node per piece, and at least
// three, or NewStack refuses it.
//
// Example:
//
//	s := stack.NewTestStack(t, stack.WithPiriCount(3), stack.WithFailureDomains(), stack.WithIngotStripe(2, 1))
func WithIngotStripe(k, m int) Option {
	return func(c *config) {
		c.ingotStripe = &manifest.StripeSpec{K: k, M: m}
	}
}

// WithSnapshot boots the stack from a saved snapshot at a filesystem
// path. Use this for snapshots living outside the smelt module (e.g.
// ones you saved yourself via `smelt snapshot save`, or extras committed
// alongside your tests). For consumers of smelt as a Go dependency,
// prefer WithEmbeddedSnapshot — filesystem paths into the smelt repo
// don't exist in a consumer's checkout.
//
// The snapshot directory must contain the layout produced by `smelt
// snapshot save` (manifest.json, smelt.yml, blockchain/, keys/, proofs/,
// volumes/). Topology comes from the snapshot's embedded smelt.yml —
// pairing with WithPiriCount or WithPiriNodes fails the stack's start
// (NewStack returns the error, NewTestStack fails the test). Image references in your .env must match what the snapshot
// was saved against (the Go SDK does not emit a drift warning; that's
// the test author's responsibility).
//
// CI should exercise the cold-boot path. Skip in CI via an env check:
//
//	var opts []stack.Option
//	if os.Getenv("SMELT_TEST_NO_SNAPSHOT") == "" {
//	    opts = append(opts, stack.WithSnapshot("../../snapshots/3-piri-postgres-s3"))
//	}
//	s := stack.NewTestStack(t, opts...)
func WithSnapshot(path string) Option {
	return func(c *config) {
		c.snapshotPath = path
	}
}

// WithEmbeddedSnapshot boots the stack from a snapshot bundled with the
// smelt Go module. This is the recommended path for external consumers
// — the snapshot travels with the Go import, so there are no filesystem
// paths to reason about:
//
//	s := stack.NewTestStack(t,
//	    stack.WithEmbeddedSnapshot("3-piri-postgres-s3"),
//	)
//
// Discover available names at runtime via stack.ListEmbeddedSnapshots().
// Incompatible with WithSnapshot, WithPiriCount, WithPiriNodes. The
// SMELT_TEST_NO_SNAPSHOT env-var skip pattern applies the same as with
// WithSnapshot.
func WithEmbeddedSnapshot(name string) Option {
	return func(c *config) {
		c.embeddedSnapshotName = name
	}
}
