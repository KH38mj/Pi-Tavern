package pirpc

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const excludedBuiltinTools = "bash,read,edit,write,grep,find,ls,ask_question,ask_user_question,todo,subagent"

// buildRPCArgs keeps the RPC bridge explicit and removes the unsupported Pi
// 1.3.0 --sysprompt flag. Bundled runs also disable all auto-discovered
// extensions/skills/prompts/MCP; only the host bridge extension is loaded.
func buildRPCArgs(src PiSource, extPath string) []string {
	return buildRPCArgsWithResources(src, extPath, RuntimeResources{})
}

func buildRPCArgsWithResources(src PiSource, extPath string, res RuntimeResources) []string {
	args := append([]string{}, src.BaseArgs...)
	args = append(args,
		"--mode", "rpc",
		"--no-builtin-tools",
		"--exclude-tools", excludedBuiltinTools,
		"--no-context-files",
		"--no-session",
	)
	if src.Kind == "bundled" {
		// Keep implicit discovery disabled; only host-approved explicit paths load.
		args = append(args, "--no-extensions", "--no-skills", "--no-prompt-templates")
		if res.MCPConfig == "" {
			args = append(args, "--no-mcp")
		} else {
			// MCP support is a built-in extension; --no-extensions disabled it,
			// so opt it back in explicitly; it reads <agent-dir>/mcp.json.
			args = append(args, "-e", "builtin:mcp")
		}
	} else {
		args = append(args, "--no-skills", "--no-prompt-templates", "--no-mcp")
	}
	args = append(args, "-e", extPath)
	if src.Kind == "bundled" {
		for _, p := range res.Extensions {
			args = append(args, "-e", p)
		}
		for _, p := range res.Skills {
			args = append(args, "--skill", p)
		}
		for _, p := range res.PromptTemplates {
			args = append(args, "--prompt-template", p)
		}
	}
	return args
}

// prepareChildEnv builds the child process environment. Bundled runtime uses a
// dedicated allowlisted environment under the data directory, never inheriting
// personal credentials, NODE_OPTIONS/NODE_PATH, proxy variables or package
// search paths. External Pi is the explicit compatibility path and keeps its
// user environment, but still removes code-injection variables.
func prepareChildEnv(dataDir string, src PiSource, agentDir, bridgeURL, bridgeToken string) ([]string, error) {
	if src.Kind == "bundled" {
		home := filepath.Join(dataDir, "pi-home")
		tmp := filepath.Join(dataDir, "pi-tmp")
		roaming := filepath.Join(home, "AppData", "Roaming")
		local := filepath.Join(home, "AppData", "Local")
		for _, d := range []string{agentDir, home, tmp, roaming, local} {
			if d == "" {
				continue
			}
			if err := os.MkdirAll(d, 0o755); err != nil {
				return nil, err
			}
		}
		m := map[string]string{
			"HOME":                   home,
			"USERPROFILE":            home,
			"APPDATA":                roaming,
			"LOCALAPPDATA":           local,
			"TEMP":                   tmp,
			"TMP":                    tmp,
			"PATH":                   filepath.Dir(src.Bin),
			"PI_CODING_AGENT_DIR":    agentDir,
			"PI_TAVERN_BRIDGE_URL":   bridgeURL,
			"PI_TAVERN_BRIDGE_TOKEN": bridgeToken,
		}
		for _, k := range []string{"SystemRoot", "WINDIR", "COMSPEC", "PATHEXT", "OS", "SystemDrive"} {
			if v := os.Getenv(k); v != "" {
				m[k] = v
			}
		}
		return envMapSlice(m), nil
	}

	// External Pi: filter only code-injection, web-auth, and runtime-selection variables.
	blocked := map[string]bool{
		"NODE_OPTIONS": true, "NODE_PATH": true,
		"PI_TAVERN_PI_RUNTIME": true, "PI_TAVERN_PI_BIN": true,
		"PI_TAVERN_WEB_TOKEN": true,
		"PI_CODING_AGENT_DIR": true, "PI_TAVERN_BRIDGE_URL": true, "PI_TAVERN_BRIDGE_TOKEN": true,
	}
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		i := strings.IndexByte(entry, '=')
		if i <= 0 {
			continue
		}
		k := entry[:i]
		if blocked[strings.ToUpper(k)] {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"PI_CODING_AGENT_DIR="+agentDir,
		"PI_TAVERN_BRIDGE_URL="+bridgeURL,
		"PI_TAVERN_BRIDGE_TOKEN="+bridgeToken,
	)
	sort.Strings(env)
	return env, nil
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		b.max = 8 * 1024
	}
	n := len(p)
	if len(p) >= b.max {
		b.buf.Reset()
		_, _ = b.buf.Write(p[len(p)-b.max:])
		return n, nil
	}
	if b.buf.Len()+len(p) > b.max {
		old := append([]byte(nil), b.buf.Bytes()...)
		keep := b.max - len(p)
		b.buf.Reset()
		if keep > 0 && len(old) > keep {
			_, _ = b.buf.Write(old[len(old)-keep:])
		} else if keep > 0 {
			_, _ = b.buf.Write(old)
		}
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
