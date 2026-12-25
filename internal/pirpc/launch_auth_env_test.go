package pirpc

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareChildEnvStripsWebAuthToken(t *testing.T) {
	t.Setenv("PI_TAVERN_WEB_TOKEN", "should-never-leak-to-pi-subprocess")
	dataDir := t.TempDir()
	agentDir := filepath.Join(dataDir, "pi")

	for _, kind := range []string{"bundled", "external"} {
		src := PiSource{Kind: kind, Bin: filepath.Join(dataDir, "pi-bin")}
		env, err := prepareChildEnv(dataDir, src, agentDir, "http://127.0.0.1:1234", "bridge-tok")
		if err != nil {
			t.Fatalf("prepareChildEnv(%s): %v", kind, err)
		}
		for _, entry := range env {
			if strings.HasPrefix(strings.ToUpper(entry), "PI_TAVERN_WEB_TOKEN=") || strings.Contains(entry, "should-never-leak-to-pi-subprocess") {
				t.Fatalf("prepareChildEnv(%s) leaked PI_TAVERN_WEB_TOKEN: %q", kind, entry)
			}
		}
	}
}
