package job

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/config"
)

func testSpec() *Spec {
	return &Spec{
		JobID: "j1",
		Cwd:   "/tmp",
		Argv:  []string{"sleep", "5"},
		Config: &config.Config{
			OpenSearchURL:      "http://127.0.0.1:9200",
			OpenSearchPassword: "secret",
		},
	}
}

func TestSpecRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteSpec(&buf, testSpec()); err != nil {
		t.Fatalf("WriteSpec: %v", err)
	}
	got, err := ReadSpec(&buf)
	if err != nil {
		t.Fatalf("ReadSpec: %v", err)
	}
	if got.JobID != "j1" || len(got.Argv) != 2 || got.Config == nil {
		t.Fatalf("round-trip lost fields: %+v", got)
	}
	if got.Config.OpenSearchPassword != "secret" {
		t.Error("the resolved credential must travel with the spec; the worker has no keyring")
	}
}

func TestReadSpecRejectsBadPayloads(t *testing.T) {
	cases := map[string]string{
		"empty":          "",
		"not json":       "not json",
		"no job id":      `{"cwd":"/tmp","argv":["sleep"],"config":{"opensearch_password":"p"}}`,
		"no argv":        `{"job_id":"j","cwd":"/tmp","config":{"opensearch_password":"p"}}`,
		"no cwd":         `{"job_id":"j","argv":["sleep"],"config":{"opensearch_password":"p"}}`,
		"no config":      `{"job_id":"j","cwd":"/tmp","argv":["sleep"]}`,
		"no credentials": `{"job_id":"j","cwd":"/tmp","argv":["sleep"],"config":{}}`,
	}
	for name, payload := range cases {
		if _, err := ReadSpec(strings.NewReader(payload)); err == nil {
			t.Errorf("%s: ReadSpec accepted the payload", name)
		}
	}
}

func TestReadSpecRejectsOversize(t *testing.T) {
	big := strings.Repeat("x", MaxSpecBytes+1)
	if _, err := ReadSpec(strings.NewReader(big)); err == nil {
		t.Fatal("an oversized payload must be refused, not truncated")
	}
}

func TestKeyHashNormalizesSymlinks(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	a, err := KeyHash(real, []string{"go", "build", "./..."})
	if err != nil {
		t.Fatalf("KeyHash(real): %v", err)
	}
	b, err := KeyHash(link, []string{"go", "build", "./..."})
	if err != nil {
		t.Fatalf("KeyHash(link): %v", err)
	}
	if a != b {
		t.Errorf("symlinked and real directory produced different keys (%s vs %s)", a, b)
	}

	c, err := KeyHash(real, []string{"go", "test", "./..."})
	if err != nil {
		t.Fatalf("KeyHash(other argv): %v", err)
	}
	if a == c {
		t.Error("different commands must not share a key")
	}
}

func TestMaskArgvKeepsPathsHidesSecrets(t *testing.T) {
	masked, count := MaskArgv([]string{
		"deploy", "--host", "db.internal.example", "--password=hunter2",
	})
	if count == 0 {
		t.Fatal("a credential-shaped argument must be counted as masked")
	}
	if strings.Contains(strings.Join(masked, " "), "hunter2") {
		t.Error("the secret survived masking")
	}
	if masked[2] != "db.internal.example" {
		t.Errorf("host name = %q, want it readable (addresses are not secrets)", masked[2])
	}
}

func TestSanitizedEnvDropsTheCredential(t *testing.T) {
	env := []string{
		"PATH=/usr/bin",
		"OPENSEARCH_PASSWORD=pw-123456",
		"OPENSEARCH_USER=admin",
		"BUILD_FLAGS=--pw-123456",
	}
	got := SanitizedEnv(env, "pw-123456")
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, "pw-123456") {
		t.Errorf("the password survived sanitizing: %v", got)
	}
	if !strings.Contains(joined, "PATH=/usr/bin") || !strings.Contains(joined, "OPENSEARCH_USER=admin") {
		t.Errorf("sanitizing dropped unrelated variables: %v", got)
	}
}

func TestWrapperPrefix(t *testing.T) {
	got := WrapperPrefix("j1")
	if len(got) != 4 || got[1] != "job" || got[2] != "__run" || got[3] != "j1" {
		t.Fatalf("WrapperPrefix = %v, want [<exe> job __run j1]", got)
	}
	if got[0] == "" {
		t.Error("the executable name must not be empty")
	}
}

func TestCollectMaxBytes(t *testing.T) {
	if got := collectMaxBytes(0, 64<<10, 8<<10); got != 0 {
		t.Errorf("rotation off must be unlimited: got %d, want 0", got)
	}
	if got := collectMaxBytes(8<<20, 64<<10, 8<<10); got != 8<<20+(64<<10)+(8<<10) {
		t.Errorf("budget = %d, want segment + chunk + window", got)
	}
	if got := collectMaxBytes(1<<10, 64<<10, 8<<10); got != client.DefaultExecMaxBytes {
		t.Errorf("small segment = %d, want the %d floor", got, client.DefaultExecMaxBytes)
	}
}
