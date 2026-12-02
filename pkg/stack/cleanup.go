package stack

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// stackProjectPrefix is the compose project-name prefix every pkg/stack
// stack uses (see sanitizeTestName + start). Containers, volumes, and
// networks created by a stack inherit this as a name prefix, which lets
// the sweeper find them without knowing individual test names.
const stackProjectPrefix = "smeltery-"

// dumpProjectLogs writes every container's logs for the given compose project
// to logf. Called on a failed start, and from NewTestStack's t.Cleanup on test
// failure — logs survive into the test output (and thus into CI job output)
// even after subsequent teardown and Ryuk reaping remove the containers
// themselves.
//
// Uses the docker CLI (rather than the testcontainers API) so we don't need
// to enumerate service names, and so it works even when the compose stack
// failed mid-Up with only some services running.
func dumpProjectLogs(logf func(string, ...any), projectName string) {
	filter := "label=com.docker.compose.project=" + projectName
	out, err := exec.Command("docker", "ps", "-a",
		"--filter", filter,
		"--format", "{{.Names}}").Output()
	if err != nil {
		logf("smeltery: listing containers for project %s failed: %v", projectName, err)
		return
	}
	names := splitLines(string(out))
	if len(names) == 0 {
		logf("smeltery: no containers found for project %s", projectName)
		return
	}
	// One state line per container first, so the summary reads as a table
	// before the log walls. ExitCode/OOMKilled/RestartCount is the evidence
	// that distinguishes "crashed", "OOM-killed", and "never became healthy"
	// — docker logs alone can't (a SIGKILLed process logs nothing).
	for _, name := range names {
		state, err := exec.Command("docker", "inspect", "--format",
			"status={{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}}"+
				" restarts={{.RestartCount}} started={{.State.StartedAt}} finished={{.State.FinishedAt}}",
			name).CombinedOutput()
		if err != nil {
			logf("=== container state: %s === inspect failed: %v", name, err)
			continue
		}
		logf("=== container state: %s === %s", name, strings.TrimSpace(string(state)))
	}
	for _, name := range names {
		logs, _ := exec.Command("docker", "logs", "--tail", "200", name).CombinedOutput()
		logf("=== container logs: %s ===\n%s", name, logs)
	}
}

// CleanupLeaked removes containers and volumes left behind by prior
// pkg/stack test runs that didn't tear down cleanly (SIGKILL, panic,
// `keepOnFailure` without manual cleanup, oom-killed test binary, etc.).
// Call it from TestMain before running tests to start from a clean slate:
//
//	func TestMain(m *testing.M) {
//	    ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
//	    if err := stack.CleanupLeaked(ctx); err != nil {
//	        log.Printf("cleanup warning: %v", err)
//	    }
//	    cancel()
//	    os.Exit(m.Run())
//	}
//
// Only removes resources whose names start with "smeltery-" (the compose
// project prefix every stack uses). Does not touch the shared
// `forge-network` since it's reused across test runs, and does not
// interfere with a parallel test suite running against the same host —
// unless that suite ALSO uses pkg/stack and happens to be live when
// CleanupLeaked runs. For single-suite test machines this is safe.
func CleanupLeaked(ctx context.Context) error {
	if err := removeByPrefix(ctx, leakedContainers, stackProjectPrefix); err != nil {
		return fmt.Errorf("cleanup containers: %w", err)
	}
	if err := removeByPrefix(ctx, leakedVolumes, stackProjectPrefix); err != nil {
		return fmt.Errorf("cleanup volumes: %w", err)
	}
	return nil
}

type listRemover struct {
	list   func(ctx context.Context, namePrefix string) ([]string, error)
	remove func(ctx context.Context, ids []string) error
}

var leakedContainers = listRemover{
	list: func(ctx context.Context, namePrefix string) ([]string, error) {
		out, err := exec.CommandContext(ctx, "docker", "ps", "-a",
			"--filter", "name="+namePrefix,
			"--format", "{{.ID}}").Output()
		if err != nil {
			return nil, err
		}
		return splitLines(string(out)), nil
	},
	remove: func(ctx context.Context, ids []string) error {
		args := append([]string{"rm", "-f"}, ids...)
		return exec.CommandContext(ctx, "docker", args...).Run()
	},
}

var leakedVolumes = listRemover{
	list: func(ctx context.Context, namePrefix string) ([]string, error) {
		out, err := exec.CommandContext(ctx, "docker", "volume", "ls",
			"--filter", "name="+namePrefix,
			"--format", "{{.Name}}").Output()
		if err != nil {
			return nil, err
		}
		return splitLines(string(out)), nil
	},
	remove: func(ctx context.Context, names []string) error {
		args := append([]string{"volume", "rm", "-f"}, names...)
		return exec.CommandContext(ctx, "docker", args...).Run()
	},
}

func removeByPrefix(ctx context.Context, r listRemover, prefix string) error {
	ids, err := r.list(ctx, prefix)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	return r.remove(ctx, ids)
}

func splitLines(s string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			out = append(out, line)
		}
	}
	return out
}
