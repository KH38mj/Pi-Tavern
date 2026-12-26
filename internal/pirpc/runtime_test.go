package pirpc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

type syntheticRuntime struct {
	root     string
	manifest runtimeManifest
	raw      []byte
}

func writeSyntheticRuntime(t *testing.T) syntheticRuntime {
	t.Helper()
	root := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("node/node.exe", "fake-node-binary-not-executed\n")
	mustWrite("pi/dist/bundle/cli.js", "console.log('fake pi cli');\n")
	mustWrite("pi/package.json", `{"name":"@qa/pi-runtime","version":"1.3.0"}`)
	mustWrite("licenses.json", `{"components":[]}`)
	mustWrite("extensions/probe.ts", "export default function () {}\n")

	fileHash := func(rel string) (int64, string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		h, err := sha256File(p)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size(), h
	}
	tree := func() (int, int64, string) {
		t.Helper()
		var entries []treeEntry
		var total int64
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == root || d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if relSlash == runtimeManifestName {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			h, err := sha256File(path)
			if err != nil {
				return err
			}
			entries = append(entries, treeEntry{rel: relSlash, size: info.Size(), hash: h})
			total += info.Size()
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
		h := sha256.New()
		for _, e := range entries {
			fmt.Fprintf(h, "%s  %d  %s\n", e.hash, e.size, e.rel)
		}
		return len(entries), total, hex.EncodeToString(h.Sum(nil))
	}

	nodeSize, nodeSHA := fileHash("node/node.exe")
	entrySize, entrySHA := fileHash("pi/dist/bundle/cli.js")
	pkgSize, pkgSHA := fileHash("pi/package.json")
	licSize, licSHA := fileHash("licenses.json")
	extSize, extSHA := fileHash("extensions/probe.ts")
	treeCount, treeBytes, treeSHA := tree()

	m := runtimeManifest{
		Schema:                 runtimeSchema,
		OS:                     runtime.GOOS,
		Arch:                   map[string]string{"amd64": "x64", "arm64": "arm64", "386": "ia32"}[runtime.GOARCH],
		RPCProtocol:            runtimeRPCProtocol,
		AdapterContractVersion: runtimeAdapterVer,
	}
	m.Node.Version = "22.21.0"
	m.Node.Path = "node/node.exe"
	m.Node.Size = nodeSize
	m.Node.SHA256 = nodeSHA
	m.Pi.Name = "@qa/pi-runtime"
	m.Pi.Version = "1.3.0"
	m.Pi.EntryPath = "pi/dist/bundle/cli.js"
	m.Pi.Size = entrySize
	m.Pi.SHA256 = entrySHA
	m.Pi.PackageJSONPath = "pi/package.json"
	m.Pi.PackageJSONSize = pkgSize
	m.Pi.PackageJSONSHA = pkgSHA
	m.Licenses.Path = "licenses.json"
	m.Licenses.Size = licSize
	m.Licenses.SHA256 = licSHA
	m.TrustedExtensions = append(m.TrustedExtensions, struct {
		Name   string `json:"name"`
		Path   string `json:"path"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}{Name: "probe", Path: "extensions/probe.ts", Size: extSize, SHA256: extSHA})
	m.RuntimeTree.SHA256 = treeSHA
	m.RuntimeTree.FileCount = treeCount
	m.RuntimeTree.TotalBytes = treeBytes
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, runtimeManifestName), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return syntheticRuntime{root: root, manifest: m, raw: raw}
}

func TestClientDefersRuntimeValidationUntilFirstUse(t *testing.T) {
	rt := writeSyntheticRuntime(t)
	t.Setenv(EnvPiRuntimeDir, rt.root)
	cli, err := NewClient(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if _, ok := runtimeValidationCache.Load(rt.root); ok {
		t.Fatal("creating the desktop handler must not scan the bundled runtime")
	}
	// Damage after constructor and before first use must not be masked by
	// a successful validation cached while creating the desktop window.
	if err := os.Remove(filepath.Join(rt.root, "extensions", "probe.ts")); err != nil {
		t.Fatal(err)
	}
	if status := cli.GetStatus(context.Background()); status.Available || status.Running || status.ErrorMessage == "" {
		t.Fatalf("invalid runtime reported ready: %+v", status)
	}
	if _, _, err := cli.ListModels(context.Background()); err == nil {
		t.Fatal("invalid runtime must be rejected before model discovery")
	}
}

func TestResolveBundledRuntimeValidAndFailClosed(t *testing.T) {
	rt := writeSyntheticRuntime(t)
	ResetRuntimeValidationCache()
	t.Setenv(EnvPiRuntimeDir, rt.root)
	t.Setenv(EnvPiBin, filepath.Join(rt.root, "must-not-fallback.bin"))

	src, err := ResolvePiSource()
	if err != nil {
		t.Fatalf("ResolvePiSource failed: %v", err)
	}
	if src.Kind != "bundled" || !src.Isolated || src.PiVersion != "1.3.0" || src.NodeVersion != "22.21.0" {
		t.Fatalf("unexpected source: %+v", src)
	}
	if filepath.Base(src.Bin) != "node.exe" || len(src.BaseArgs) != 1 || !strings.HasSuffix(src.BaseArgs[0], "cli.js") {
		t.Fatalf("unexpected launch path: %+v", src)
	}
	if strings.Contains(src.Display, rt.root) {
		t.Fatalf("public display leaked runtime path: %q", src.Display)
	}
	if got := resolvePiAgentDir(t.TempDir(), src); !strings.HasSuffix(filepath.ToSlash(got), "/pi") {
		t.Fatalf("expected bundled agent dir under data root, got %q", got)
	}

	// Missing runtime file must fail closed, not fall back to PI_TAVERN_PI_BIN.
	if err := os.Remove(filepath.Join(rt.root, "node", "node.exe")); err != nil {
		t.Fatal(err)
	}
	ResetRuntimeValidationCache()
	if _, err := ResolvePiSource(); err == nil {
		t.Fatalf("expected missing runtime file error, got nil")
	} else if !strings.Contains(err.Error(), "内置 Pi 运行时") {
		t.Fatalf("expected diagnosable bundled error, got: %v", err)
	}
}

func TestBundledRuntimeManifestAndTreeValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, rt syntheticRuntime)
		want   string
	}{
		{
			name: "manifest hash mismatch",
			mutate: func(t *testing.T, rt syntheticRuntime) {
				var m runtimeManifest
				if err := json.Unmarshal(rt.raw, &m); err != nil {
					t.Fatal(err)
				}
				m.Node.SHA256 = strings.Repeat("0", 64)
				b, _ := json.Marshal(m)
				if err := os.WriteFile(filepath.Join(rt.root, runtimeManifestName), b, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: "Node 校验失败",
		},
		{
			name: "platform mismatch",
			mutate: func(t *testing.T, rt syntheticRuntime) {
				var m runtimeManifest
				if err := json.Unmarshal(rt.raw, &m); err != nil {
					t.Fatal(err)
				}
				m.OS = "plan9"
				b, _ := json.Marshal(m)
				if err := os.WriteFile(filepath.Join(rt.root, runtimeManifestName), b, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: "平台不匹配",
		},
		{
			name: "tree mismatch",
			mutate: func(t *testing.T, rt syntheticRuntime) {
				if err := os.WriteFile(filepath.Join(rt.root, "extra.txt"), []byte("unexpected"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: "目录树校验失败",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := writeSyntheticRuntime(t)
			tc.mutate(t, rt)
			if _, err := ValidateBundledRuntimeFresh(rt.root); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestBuildRPCArgsRemovesUnsupportedFlagAndIsolatesBundled(t *testing.T) {
	ext := filepath.Join("data", "tavern-rpc-bridge.ts")
	bundled := buildRPCArgs(PiSource{Kind: "bundled", BaseArgs: []string{"cli.js"}}, ext)
	external := buildRPCArgs(PiSource{Kind: "external"}, ext)
	for name, args := range map[string][]string{"bundled": bundled, "external": external} {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--sysprompt") {
			t.Fatalf("%s args still contain --sysprompt: %v", name, args)
		}
		if !strings.Contains(joined, "--no-context-files") || !strings.Contains(joined, "--no-session") || !strings.Contains(joined, "-e "+ext) {
			t.Fatalf("%s args missing expected isolation/bridge flags: %v", name, args)
		}
	}
	joinedBundled := strings.Join(bundled, " ")
	if !strings.Contains(joinedBundled, "--no-extensions") || !strings.Contains(joinedBundled, "--no-skills") || !strings.Contains(joinedBundled, "--no-prompt-templates") || !strings.Contains(joinedBundled, "--no-mcp") {
		t.Fatalf("bundled args missing discovery isolation flags: %v", bundled)
	}
	if strings.HasPrefix(bundled[0], "--") {
		t.Fatalf("entry path must precede flags: %v", bundled)
	}
}

func TestPrepareChildEnvBundledDoesNotInheritPersonalEnvironment(t *testing.T) {
	t.Setenv("PI_TEST_SENTINEL_SECRET", "do-not-leak")
	t.Setenv("OPENAI_API_KEY", "sk-test-personal")
	t.Setenv("NODE_OPTIONS", "--require evil.js")
	t.Setenv("NODE_PATH", `C:\personal\node_modules`)
	t.Setenv("SystemRoot", os.Getenv("SystemRoot"))

	dataDir := t.TempDir()
	agentDir := filepath.Join(dataDir, "pi")
	src := PiSource{Kind: "bundled", Bin: filepath.Join(dataDir, "runtime", "node", "node.exe")}
	env, err := prepareChildEnv(dataDir, src, agentDir, "http://127.0.0.1:1", "tok-fixture")
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, e := range env {
		if i := strings.IndexByte(e, '='); i > 0 {
			m[e[:i]] = e[i+1:]
		}
	}
	for _, k := range []string{"PI_TEST_SENTINEL_SECRET", "OPENAI_API_KEY", "NODE_OPTIONS", "NODE_PATH"} {
		if _, ok := m[k]; ok {
			t.Fatalf("bundled env inherited blocked variable %s", k)
		}
	}
	if m["HOME"] == "" || !strings.HasPrefix(filepath.Clean(m["HOME"]), filepath.Clean(dataDir)) {
		t.Fatalf("HOME not isolated under data dir: %q", m["HOME"])
	}
	if m["PI_CODING_AGENT_DIR"] != agentDir {
		t.Fatalf("agent dir mismatch: %q", m["PI_CODING_AGENT_DIR"])
	}
	if m["PATH"] != filepath.Dir(src.Bin) {
		t.Fatalf("PATH should contain only runtime node dir, got %q", m["PATH"])
	}
	if m["PI_TAVERN_BRIDGE_URL"] != "http://127.0.0.1:1" || m["PI_TAVERN_BRIDGE_TOKEN"] != "tok-fixture" {
		t.Fatalf("bridge env missing: %+v", m)
	}
}

func TestBoundedBufferKeepsTail(t *testing.T) {
	b := &boundedBuffer{max: 8}
	if _, err := b.Write([]byte("123456")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "56abcdef" {
		t.Fatalf("unexpected bounded buffer: %q", got)
	}
}

func TestDiscoverPackagedRuntimeRootAndVersionPointer(t *testing.T) {
	exeDir := t.TempDir()
	if _, found, err := discoverPackagedRuntimeRoot(exeDir); err != nil || found {
		t.Fatalf("expected no packaged runtime, found=%v err=%v", found, err)
	}
	base := filepath.Join(exeDir, "runtime")
	platform := filepath.Join(base, runtime.GOOS+"-"+runtimeArchTag())
	if err := os.MkdirAll(platform, 0o755); err != nil {
		t.Fatal(err)
	}
	v1 := writeSyntheticRuntime(t)
	target1 := filepath.Join(platform, "pi-1.3.0")
	if err := os.Rename(v1.root, target1); err != nil {
		t.Fatal(err)
	}
	root, found, err := discoverPackagedRuntimeRoot(exeDir)
	if err != nil || !found || filepath.Clean(root) != filepath.Clean(target1) {
		t.Fatalf("single version discovery: root=%q found=%v err=%v", root, found, err)
	}
	// Multiple versions without a pointer must fail closed instead of guessing.
	if err := os.MkdirAll(filepath.Join(platform, "pi-1.4.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := discoverPackagedRuntimeRoot(exeDir); err == nil {
		t.Fatal("expected ambiguous packaged runtime error")
	}
	if err := os.WriteFile(filepath.Join(base, "active.txt"), []byte(runtime.GOOS+"-"+runtimeArchTag()+"/pi-1.3.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, found, err = discoverPackagedRuntimeRoot(exeDir)
	if err != nil || !found || filepath.Clean(root) != filepath.Clean(target1) {
		t.Fatalf("pointer discovery: root=%q found=%v err=%v", root, found, err)
	}
	// A pointer to a missing version also fails closed.
	if err := os.WriteFile(filepath.Join(base, "active.txt"), []byte("windows-x64/missing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := discoverPackagedRuntimeRoot(exeDir); err == nil {
		t.Fatal("expected missing pointer target error")
	}
}

// Manifest size/mtime can be restored by the writer; a bundled runtime manifest
// edited with preserved metadata must still be re-hashed and rejected.
func TestResolveBundledSourceRehashesManifestWhenMetadataIsPreserved(t *testing.T) {
	rt := writeSyntheticRuntime(t)
	ResetRuntimeValidationCache()
	t.Cleanup(ResetRuntimeValidationCache)

	manifestPath := filepath.Join(rt.root, runtimeManifestName)
	old := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(manifestPath, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveBundledSource(rt.root); err != nil {
		t.Fatalf("first resolveBundledSource failed: %v", err)
	}

	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	swapped := bytes.Replace(raw, []byte(`"version":"1.3.0"`), []byte(`"version":"1.3.1"`), 1)
	if bytes.Equal(swapped, raw) {
		t.Fatal("fixture: manifest version field not found")
	}
	before, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, swapped, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(manifestPath, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("precondition: metadata not preserved size=%d/%d mod=%v/%v", after.Size(), before.Size(), after.ModTime(), before.ModTime())
	}

	if _, err := resolveBundledSource(rt.root); err == nil {
		t.Fatal("bundled runtime manifest change with preserved metadata was served from cache")
	}
}
