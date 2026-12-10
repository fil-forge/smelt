package stack

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fil-forge/smelt"
	"github.com/fil-forge/smelt/pkg/generate"
	"github.com/fil-forge/smelt/pkg/manifest"
)

func TestExtractFiles(t *testing.T) {
	tempDir := t.TempDir()
	if err := extractFiles(tempDir); err != nil {
		t.Fatalf("extractFiles failed: %v", err)
	}

	expectedFiles := []string{
		"compose.yml",
		".env",
		"systems/blockchain/compose.yml",
		"systems/blockchain/state/deployed-addresses.json",
		"systems/piri/entrypoint.sh",
		"systems/upload/compose.yml",
		"systems/guppy/compose.yml",
	}

	for _, f := range expectedFiles {
		path := filepath.Join(tempDir, f)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Errorf("expected file %s to exist", f)
		}
	}

	generatedDirs := []string{
		"generated/keys",
		"generated/proofs",
	}

	for _, d := range generatedDirs {
		path := filepath.Join(tempDir, d)
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			t.Errorf("expected directory %s to exist", d)
		} else if !info.IsDir() {
			t.Errorf("expected %s to be a directory", d)
		}
	}
}

func TestGenerateKeys(t *testing.T) {
	keysDir := t.TempDir()
	nodes := []manifest.ResolvedPiriNode{
		{Name: "piri-0", Index: 0, Storage: manifest.StorageSpec{DB: "sqlite", Blob: "filesystem"}},
	}

	hilts, ingots := manifest.DefaultNetworks()
	err := generate.GenerateKeys(keysDir, nodes, hilts, ingots, false)
	if err != nil {
		t.Fatalf("GenerateKeys failed: %v", err)
	}

	// Verify Ed25519 keys were generated for piri-0.
	for _, ext := range []string{".pem", ".pub"} {
		path := filepath.Join(keysDir, "piri-0"+ext)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Errorf("expected piri-0%s to exist", ext)
		}
	}

	// Verify non-piri service keys.
	for _, svc := range []string{"upload", "indexer", "delegator", "signing-service", "etracker"} {
		path := filepath.Join(keysDir, svc+".pem")
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Errorf("expected %s.pem to exist", svc)
		}
	}

	// Verify EVM keys.
	for _, k := range []string{"payer-key.hex", "piri-0-wallet.hex"} {
		path := filepath.Join(keysDir, k)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Errorf("expected %s to exist", k)
		}
	}
}

func TestEmbeddedFilesExist(t *testing.T) {
	files := []string{
		"compose.yml",
		".env",
		"systems/blockchain/state/deployed-addresses.json",
		"systems/piri/config/piri-base-config.toml",
		"systems/piri/config/piri-indexing.toml",
		"systems/piri/config/piri-overrides.toml",
		// Bind-mount sources for one-shot/init containers: a missing embed
		// makes docker create an empty directory in their place and the
		// service fails to start only inside SDK stacks (CI), not `make up`.
		"systems/delegator/allow-piri.sh",
		"systems/hilt/register-provider.sh",
		"systems/upload/register-providers.sh",
		"systems/ingot/openbao/init.sh",
		"systems/hilt/openbao/init.sh",
		"systems/common/openbao/bootstrap.sh",
		"systems/common/postgres-init.sh",
		// Rendered per instance by the generator, so the template has to
		// travel with the module too.
		"systems/ingot/config/config.yaml.tmpl",
		"systems/ingot/openbao/config.hcl.tmpl",
		"systems/hilt/openbao/config.hcl.tmpl",
	}

	for _, f := range files {
		data, err := smelt.EmbeddedFiles.ReadFile(f)
		if err != nil {
			t.Errorf("failed to read embedded file %s: %v", f, err)
			continue
		}
		if len(data) == 0 {
			t.Errorf("embedded file %s is empty", f)
		}
	}
}

func TestDefaultConfig(t *testing.T) {
	cfg := defaultConfig()

	if cfg.timeout == 0 {
		t.Error("expected default timeout to be non-zero")
	}

	env := cfg.buildEnv()
	if len(env) != 0 {
		t.Errorf("expected empty env map with no overrides, got %d entries", len(env))
	}

	cfg.piriImage = "test-piri:latest"
	cfg.guppyImage = "test-guppy:latest"
	env = cfg.buildEnv()

	if env["PIRI_IMAGE"] != "test-piri:latest" {
		t.Errorf("expected PIRI_IMAGE=test-piri:latest, got %s", env["PIRI_IMAGE"])
	}
	if env["GUPPY_IMAGE"] != "test-guppy:latest" {
		t.Errorf("expected GUPPY_IMAGE=test-guppy:latest, got %s", env["GUPPY_IMAGE"])
	}
}

func TestOptions(t *testing.T) {
	cfg := defaultConfig()

	WithPiriImage("my-piri:v1")(cfg)
	if cfg.piriImage != "my-piri:v1" {
		t.Errorf("WithPiriImage failed: got %s", cfg.piriImage)
	}

	WithGuppyImage("my-guppy:v1")(cfg)
	if cfg.guppyImage != "my-guppy:v1" {
		t.Errorf("WithGuppyImage failed: got %s", cfg.guppyImage)
	}

	WithKeepOnFailure()(cfg)
	if !cfg.keepOnFailure {
		t.Error("WithKeepOnFailure failed")
	}
}

func TestResolveNodes(t *testing.T) {
	t.Run("DefaultSingleNode", func(t *testing.T) {
		cfg := defaultConfig()
		nodes := cfg.resolveNodes()
		if len(nodes) != 1 {
			t.Fatalf("expected 1 node, got %d", len(nodes))
		}
		if nodes[0].Name != "piri-0" {
			t.Errorf("expected piri-0, got %s", nodes[0].Name)
		}
		if nodes[0].Storage.DB != manifest.DBSQLite {
			t.Errorf("expected sqlite, got %s", nodes[0].Storage.DB)
		}
	})

	t.Run("WithPiriCount", func(t *testing.T) {
		cfg := defaultConfig()
		WithPiriCount(3)(cfg)
		nodes := cfg.resolveNodes()
		if len(nodes) != 3 {
			t.Fatalf("expected 3 nodes, got %d", len(nodes))
		}
		for i, n := range nodes {
			if n.Name != "piri-"+string(rune('0'+i)) {
				t.Errorf("node %d: expected piri-%d, got %s", i, i, n.Name)
			}
		}
	})

	t.Run("WithPiriNodes", func(t *testing.T) {
		cfg := defaultConfig()
		WithPiriNodes(
			PiriNodeConfig{Postgres: true, S3: true},
			PiriNodeConfig{},
		)(cfg)
		nodes := cfg.resolveNodes()
		if len(nodes) != 2 {
			t.Fatalf("expected 2 nodes, got %d", len(nodes))
		}
		if nodes[0].Storage.DB != manifest.DBPostgres || nodes[0].Storage.Blob != manifest.BlobS3 {
			t.Errorf("node 0: expected postgres/s3, got %s/%s", nodes[0].Storage.DB, nodes[0].Storage.Blob)
		}
		if nodes[1].Storage.DB != manifest.DBSQLite || nodes[1].Storage.Blob != manifest.BlobFS {
			t.Errorf("node 1: expected sqlite/filesystem, got %s/%s", nodes[1].Storage.DB, nodes[1].Storage.Blob)
		}
	})

	t.Run("WithFailureDomains", func(t *testing.T) {
		cfg := defaultConfig()
		WithPiriCount(2)(cfg)
		WithFailureDomains()(cfg)
		var got []string
		for _, n := range cfg.resolveNodes() {
			got = append(got, n.Path)
		}
		want := []string{manifest.EnclosurePath(0), manifest.EnclosurePath(1)}
		if !slices.Equal(got, want) {
			t.Fatalf("paths %q, want %q", got, want)
		}
	})
}

// composeServices reads the root compose file's own services and those of
// every file it includes, an include inside an included file among them.
func TestComposeServices(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("compose.yml", "include:\n  - path: systems/swarf/compose.yml\n  - path: systems/indexing/compose.yml\n  - path: generated/compose/hilt.yml\nservices:\n  extra:\n    image: busybox\n")
	write("systems/indexing/compose.yml", "include:\n  - path: ipni/compose.yml\n")
	write("systems/indexing/ipni/compose.yml", "services:\n  ipni:\n    image: busybox\n")
	write("systems/swarf/compose.yml", "services:\n  swarf:\n    image: busybox\n  swarf-postgres:\n    image: busybox\n")
	write("generated/compose/hilt.yml", "services:\n  hilt:\n    image: busybox\n  hilt-init:\n    image: busybox\n")

	got, err := composeServices(filepath.Join(dir, "compose.yml"))
	if err != nil {
		t.Fatalf("composeServices: %v", err)
	}
	want := []string{"extra", "hilt", "hilt-init", "ipni", "swarf", "swarf-postgres"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("missing %q in %v", name, got)
		}
	}
}

func TestValidateSnapshotOptionsRefusesTopologyOptions(t *testing.T) {
	tests := []struct {
		name string
		opt  Option
	}{
		{"WithFailureDomains", WithFailureDomains()},
		{"WithIngotStripe", WithIngotStripe(2, 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultConfig()
			tt.opt(cfg)
			err := validateSnapshotOptions(cfg)
			if err == nil || !strings.Contains(err.Error(), tt.name) {
				t.Fatalf("error %v, want one naming %s", err, tt.name)
			}
		})
	}
}
