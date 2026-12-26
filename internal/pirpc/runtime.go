package pirpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// EnvPiRuntimeDir selects an assembled, integrity-checked bundled runtime.
	// It is deliberately explicit for B1; default packaged runtime discovery
	// and migration are completed in B5.
	EnvPiRuntimeDir = "PI_TAVERN_PI_RUNTIME"
	// EnvPiBin is the explicit compatibility path for a user-installed Pi CLI.
	EnvPiBin = "PI_TAVERN_PI_BIN"
)

const (
	runtimeManifestName = "manifest.json"
	runtimeSchema       = 1
	runtimeRPCProtocol  = "jsonl-v1"
	runtimeAdapterVer   = 1
)

type runtimeManifest struct {
	Schema                 int    `json:"schema"`
	OS                     string `json:"os"`
	Arch                   string `json:"arch"`
	RPCProtocol            string `json:"rpcProtocol"`
	AdapterContractVersion int    `json:"adapterContractVersion"`
	Node                   struct {
		Version string `json:"version"`
		Path    string `json:"path"`
		Size    int64  `json:"size"`
		SHA256  string `json:"sha256"`
	} `json:"node"`
	Pi struct {
		Name            string `json:"name"`
		Version         string `json:"version"`
		EntryPath       string `json:"entryPath"`
		Size            int64  `json:"size"`
		SHA256          string `json:"sha256"`
		PackageJSONPath string `json:"packageJsonPath"`
		PackageJSONSize int64  `json:"packageJsonSize"`
		PackageJSONSHA  string `json:"packageJsonSha256"`
		DeclaredDeps    any    `json:"declaredDependencies"`
	} `json:"pi"`
	TrustedExtensions []struct {
		Name   string `json:"name"`
		Path   string `json:"path"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	} `json:"trustedExtensions"`
	Licenses struct {
		Path   string `json:"path"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	} `json:"licenses"`
	RuntimeTree struct {
		SHA256     string `json:"sha256"`
		FileCount  int    `json:"fileCount"`
		TotalBytes int64  `json:"totalBytes"`
	} `json:"runtimeTree"`
}

// PiSource describes the selected Pi execution source. Paths are internal and
// must not be copied into public status or diagnostics. Use Info() for display.
type PiSource struct {
	Kind        string
	Root        string
	Bin         string
	EntryPath   string
	BaseArgs    []string
	Display     string
	PiVersion   string
	NodeVersion string
	Isolated    bool
	manifest    runtimeManifest
	manifestSHA string
}

type PiSourceInfo struct {
	Kind        string `json:"kind"`
	Version     string `json:"version,omitempty"`
	NodeVersion string `json:"nodeVersion,omitempty"`
	Display     string `json:"display,omitempty"`
}

func (s PiSource) Info() PiSourceInfo {
	return PiSourceInfo{Kind: s.Kind, Version: s.PiVersion, NodeVersion: s.NodeVersion, Display: s.Display}
}

type cachedRuntime struct {
	manifestSHA string
	source      PiSource
}

type validationFlight struct {
	done chan struct{}
	src  PiSource
	err  error
}

type nodeVersionCacheKey struct {
	bin         string
	manifestSHA string
	nodeSHA     string
	wantVersion string
}

type nodeVersionFlight struct {
	done chan struct{}
	err  error
}

// Model discovery and the first message may arrive together after the window
// opens. Deduplicate concurrent cold scans per (root, manifestSHA) without
// holding a global lock across disk I/O.
var runtimeValidationCache sync.Map // absolute root -> cachedRuntime (successful validations only)

var (
	runtimeValidationFlightMu sync.Mutex
	runtimeValidationFlights  = map[string]*validationFlight{}
)

var (
	nodeVersionCache    sync.Map // nodeVersionCacheKey -> struct{} (successful checks only)
	nodeVersionFlightMu sync.Mutex
	nodeVersionFlights  = map[nodeVersionCacheKey]*nodeVersionFlight{}
)

// ResetRuntimeValidationCache is for tests that intentionally mutate a runtime.
func ResetRuntimeValidationCache() {
	runtimeValidationCache.Range(func(k, _ any) bool {
		runtimeValidationCache.Delete(k)
		return true
	})
	nodeVersionCache.Range(func(k, _ any) bool {
		nodeVersionCache.Delete(k)
		return true
	})
}

// SourcePolicy separates runtime selection from provider/model settings.
// AllowPackaged is false for legacy pre-B5 configurations so an old personal-Pi
// setup does not silently switch to a newly added bundled runtime.
type SourcePolicy struct {
	AllowPackaged bool
	Preference    string // "auto" | "bundled" | "external"
}

func DefaultSourcePolicy() SourcePolicy {
	return SourcePolicy{AllowPackaged: true, Preference: "auto"}
}

func runtimeArchTag() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "386":
		return "ia32"
	default:
		return runtime.GOARCH
	}
}

// discoverPackagedRuntimeRoot finds runtime/<os>-<arch>/<version> next to the
// application executable. runtime/active.txt (relative path) selects a version
// during upgrade/rollback; without it exactly one version directory is required.
func discoverPackagedRuntimeRoot(exeDir string) (string, bool, error) {
	base := filepath.Join(exeDir, "runtime")
	if st, err := os.Stat(base); err != nil || !st.IsDir() {
		return "", false, nil
	}
	if raw, err := os.ReadFile(filepath.Join(base, "active.txt")); err == nil {
		rel := strings.TrimSpace(string(raw))
		if rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, "..") {
			return "", true, errors.New("随包 Pi 运行时 active.txt 版本指针无效")
		}
		root := filepath.Join(base, filepath.FromSlash(rel))
		if st, err := os.Stat(root); err != nil || !st.IsDir() {
			return "", true, fmt.Errorf("随包 Pi 运行时版本指针指向不存在的目录: %s", rel)
		}
		return root, true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", true, fmt.Errorf("随包 Pi 运行时 active.txt 不可读: %w", err)
	}
	platform := filepath.Join(base, runtime.GOOS+"-"+runtimeArchTag())
	entries, err := os.ReadDir(platform)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", true, fmt.Errorf("随包 Pi 运行时目录不可读: %w", err)
	}
	var roots []string
	for _, e := range entries {
		if e.IsDir() {
			roots = append(roots, filepath.Join(platform, e.Name()))
		}
	}
	if len(roots) == 0 {
		return "", false, nil
	}
	if len(roots) > 1 {
		return "", true, errors.New("发现多个随包 Pi 运行时版本，请用 runtime/active.txt 指定当前版本")
	}
	return roots[0], true, nil
}

// ResolvePiSource selects exactly one runtime source. An explicitly configured
// bundled runtime fails closed and never falls back to personal Pi discovery.
func ResolvePiSource() (PiSource, error) {
	return ResolvePiSourceWithPolicy(DefaultSourcePolicy())
}

func ResolvePiSourceWithPolicy(policy SourcePolicy) (PiSource, error) {
	if root := strings.TrimSpace(os.Getenv(EnvPiRuntimeDir)); root != "" {
		return resolveBundledSource(root)
	}
	if envBin := strings.TrimSpace(os.Getenv(EnvPiBin)); envBin != "" {
		st, err := os.Stat(envBin)
		if err != nil {
			return PiSource{}, fmt.Errorf("PI_TAVERN_PI_BIN is not accessible: %w", err)
		}
		if st.IsDir() {
			return PiSource{}, fmt.Errorf("PI_TAVERN_PI_BIN points to a directory: %s", envBin)
		}
		return PiSource{Kind: "external", Bin: envBin, Display: "外部 Pi (" + filepath.Base(envBin) + ")", Isolated: false}, nil
	}
	pref := strings.ToLower(strings.TrimSpace(policy.Preference))
	if pref == "" {
		pref = "auto"
	}
	if pref == "bundled" || (pref == "auto" && policy.AllowPackaged) {
		exe, err := os.Executable()
		if err != nil {
			return PiSource{}, fmt.Errorf("无法定位应用目录以查找随包 Pi 运行时: %w", err)
		}
		root, found, err := discoverPackagedRuntimeRoot(filepath.Dir(exe))
		if err != nil {
			return PiSource{}, err
		}
		if found {
			return resolveBundledSource(root)
		}
		if pref == "bundled" {
			return PiSource{}, errors.New("未找到随包 Pi 运行时：请确认 runtime/<平台>/<版本>/manifest.json 存在")
		}
	}
	if pref == "bundled" {
		return PiSource{}, errors.New("未找到随包 Pi 运行时")
	}
	nodePath, nErr := exec.LookPath("node")
	var candidates []string
	if appData := os.Getenv("APPDATA"); appData != "" {
		candidates = append(candidates, filepath.Join(appData, "npm", "node_modules", "@earendil-works", "pi-coding-agent", "dist", "bundle", "cli.js"))
	}
	if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, "AppData", "Roaming", "npm", "node_modules", "@earendil-works", "pi-coding-agent", "dist", "bundle", "cli.js"),
			filepath.Join(home, ".npm-global", "lib", "node_modules", "@earendil-works", "pi-coding-agent", "dist", "bundle", "cli.js"),
		)
	}
	if nErr == nil {
		for _, cliJS := range candidates {
			if st, sErr := os.Stat(cliJS); sErr == nil && !st.IsDir() {
				return PiSource{Kind: "external", Bin: nodePath, BaseArgs: []string{cliJS}, Display: "外部 Pi (" + filepath.Base(cliJS) + ")", Isolated: false}, nil
			}
		}
	}
	if runtime.GOOS == "windows" {
		if p, lErr := exec.LookPath("pi.cmd"); lErr == nil {
			return PiSource{Kind: "external", Bin: p, Display: "外部 Pi (pi.cmd)", Isolated: false}, nil
		}
	}
	if p, lErr := exec.LookPath("pi"); lErr == nil {
		return PiSource{Kind: "external", Bin: p, Display: "外部 Pi (pi)", Isolated: false}, nil
	}
	return PiSource{}, errors.New("未检测到可用的 Pi 运行时：未配置内置运行时，且本机未安装 pi CLI（@earendil-works/pi-coding-agent）")
}

// ExpectedPiRuntime reports whether the selected runtime policy commits the
// host to Pi RPC even if the selected runtime is corrupted/unavailable. In
// that case callers must fail closed instead of silently falling back to direct.
func ExpectedPiRuntime(policy SourcePolicy) bool {
	if strings.TrimSpace(os.Getenv(EnvPiRuntimeDir)) != "" || strings.TrimSpace(os.Getenv(EnvPiBin)) != "" {
		return true
	}
	pref := strings.ToLower(strings.TrimSpace(policy.Preference))
	if pref == "" {
		pref = "auto"
	}
	if pref == "bundled" {
		return true
	}
	if pref == "auto" && policy.AllowPackaged {
		exe, err := os.Executable()
		if err != nil {
			return false
		}
		_, found, derr := discoverPackagedRuntimeRoot(filepath.Dir(exe))
		if found || derr != nil {
			return true
		}
	}
	_, err := ResolvePiSourceWithPolicy(policy)
	return err == nil
}

func resolveBundledSource(root string) (PiSource, error) {
	absRoot, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时路径无效: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(absRoot, runtimeManifestName))
	if err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时清单不可读 (%s): %w", runtimeManifestName, err)
	}
	sum := sha256.Sum256(raw)
	manifestSHA := hex.EncodeToString(sum[:])
	if cached, ok := runtimeValidationCache.Load(absRoot); ok {
		if c := cached.(cachedRuntime); c.manifestSHA == manifestSHA {
			return c.source, nil
		}
	}

	flightKey := absRoot + "\x00" + manifestSHA
	runtimeValidationFlightMu.Lock()
	if f, ok := runtimeValidationFlights[flightKey]; ok {
		runtimeValidationFlightMu.Unlock()
		<-f.done
		return f.src, f.err
	}
	f := &validationFlight{done: make(chan struct{})}
	runtimeValidationFlights[flightKey] = f
	runtimeValidationFlightMu.Unlock()

	src, err := validateBundledRuntime(absRoot, raw, manifestSHA)
	if err == nil {
		runtimeValidationCache.Store(absRoot, cachedRuntime{manifestSHA: manifestSHA, source: src})
	}
	f.src = src
	f.err = err
	close(f.done)

	runtimeValidationFlightMu.Lock()
	delete(runtimeValidationFlights, flightKey)
	runtimeValidationFlightMu.Unlock()
	return src, err
}

// ValidateBundledRuntimeFresh validates a bundled runtime without using the
// successful-validation cache. Tests and startup use this before spawning.
func ValidateBundledRuntimeFresh(root string) (PiSource, error) {
	absRoot, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时路径无效: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(absRoot, runtimeManifestName))
	if err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时清单不可读 (%s): %w", runtimeManifestName, err)
	}
	sum := sha256.Sum256(raw)
	return validateBundledRuntime(absRoot, raw, hex.EncodeToString(sum[:]))
}

func validateBundledRuntime(root string, raw []byte, manifestSHA string) (PiSource, error) {
	if len(raw) > 2*1024*1024 {
		return PiSource{}, errors.New("内置 Pi 运行时清单过大")
	}
	var m runtimeManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时清单 JSON 无效: %w", err)
	}
	if m.Schema != runtimeSchema {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时清单版本不受支持: schema=%d", m.Schema)
	}
	if m.OS != runtime.GOOS {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时平台不匹配: 清单 os=%q，当前 os=%q", m.OS, runtime.GOOS)
	}
	wantArch := map[string]string{"amd64": "x64", "arm64": "arm64", "386": "ia32"}[runtime.GOARCH]
	if wantArch == "" || m.Arch != wantArch {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时架构不匹配: 清单 arch=%q，当前需要 %q", m.Arch, wantArch)
	}
	if m.RPCProtocol != runtimeRPCProtocol || m.AdapterContractVersion != runtimeAdapterVer {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时协议不兼容: rpcProtocol=%q adapterContractVersion=%d", m.RPCProtocol, m.AdapterContractVersion)
	}
	if strings.TrimSpace(m.Node.Version) == "" || strings.TrimSpace(m.Pi.Version) == "" || strings.TrimSpace(m.Pi.Name) == "" {
		return PiSource{}, errors.New("内置 Pi 运行时清单缺少 Node/Pi 版本")
	}

	resolve := func(rel string) (string, error) { return safeJoinRuntime(root, rel) }
	nodePath, err := resolve(m.Node.Path)
	if err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时 node 路径无效: %w", err)
	}
	entryPath, err := resolve(m.Pi.EntryPath)
	if err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时入口路径无效: %w", err)
	}
	pkgPath, err := resolve(m.Pi.PackageJSONPath)
	if err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时 package.json 路径无效: %w", err)
	}
	if err := verifyRuntimeFile(nodePath, m.Node.Size, m.Node.SHA256); err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时 Node 校验失败: %w", err)
	}
	if err := verifyRuntimeFile(entryPath, m.Pi.Size, m.Pi.SHA256); err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时入口校验失败: %w", err)
	}
	if err := verifyRuntimeFile(pkgPath, m.Pi.PackageJSONSize, m.Pi.PackageJSONSHA); err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时 package.json 校验失败: %w", err)
	}
	pkgRaw, err := os.ReadFile(pkgPath)
	if err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时 package.json 不可读: %w", err)
	}
	var pkg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(pkgRaw, &pkg); err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时 package.json 无效: %w", err)
	}
	if pkg.Version != m.Pi.Version || pkg.Name != m.Pi.Name {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时清单与 package.json 不一致: manifest=%s/%s package=%s/%s", m.Pi.Name, m.Pi.Version, pkg.Name, pkg.Version)
	}
	licPath, err := resolve(m.Licenses.Path)
	if err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时许可证路径无效: %w", err)
	}
	if err := verifyRuntimeFile(licPath, m.Licenses.Size, m.Licenses.SHA256); err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时许可证校验失败: %w", err)
	}
	for _, ext := range m.TrustedExtensions {
		p, err := resolve(ext.Path)
		if err != nil {
			return PiSource{}, fmt.Errorf("内置 Pi 运行时可信扩展路径无效 (%s): %w", ext.Name, err)
		}
		if err := verifyRuntimeFile(p, ext.Size, ext.SHA256); err != nil {
			return PiSource{}, fmt.Errorf("内置 Pi 运行时可信扩展校验失败 (%s): %w", ext.Name, err)
		}
	}
	if err := verifyRuntimeTree(root, m.RuntimeTree.SHA256, m.RuntimeTree.FileCount, m.RuntimeTree.TotalBytes); err != nil {
		return PiSource{}, fmt.Errorf("内置 Pi 运行时目录树校验失败: %w", err)
	}

	return PiSource{
		Kind:        "bundled",
		Root:        root,
		Bin:         nodePath,
		EntryPath:   entryPath,
		BaseArgs:    []string{entryPath},
		Display:     fmt.Sprintf("内置 Pi %s · Node %s", m.Pi.Version, m.Node.Version),
		PiVersion:   m.Pi.Version,
		NodeVersion: m.Node.Version,
		Isolated:    true,
		manifest:    m,
		manifestSHA: manifestSHA,
	}, nil
}

func safeJoinRuntime(root, rel string) (string, error) {
	if strings.TrimSpace(rel) == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("相对路径为空或为绝对路径: %q", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("路径越界: %q", rel)
	}
	full := filepath.Join(root, clean)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	relCheck, err := filepath.Rel(absRoot, absFull)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) || filepath.IsAbs(relCheck) {
		return "", fmt.Errorf("路径越界: %q", rel)
	}
	return absFull, nil
}

func verifyRuntimeFile(path string, wantSize int64, wantSHA string) error {
	if wantSize < 0 || len(wantSHA) != 64 {
		return errors.New("清单中的大小或 sha256 无效")
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("不是普通文件: %s", filepath.Base(path))
	}
	if st.Size() != wantSize {
		return fmt.Errorf("大小不符: got=%d want=%d", st.Size(), wantSize)
	}
	got, err := sha256File(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, wantSHA) {
		return fmt.Errorf("sha256 不符: got=%s want=%s", got, wantSHA)
	}
	return nil
}

func sha256File(path string) (string, error) {
	return hashFileWithBuffer(path, make([]byte, 256*1024))
}

func hashFileWithBuffer(path string, buf []byte) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	for {
		n, rErr := f.Read(buf)
		if n > 0 {
			if _, wErr := h.Write(buf[:n]); wErr != nil {
				return "", wErr
			}
		}
		if rErr != nil {
			if rErr == io.EOF {
				break
			}
			return "", rErr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type treeEntry struct {
	rel  string
	size int64
	hash string
}

func verifyRuntimeTree(root, wantSHA string, wantCount int, wantBytes int64) error {
	return verifyTreeWithHasher(root, wantSHA, wantCount, wantBytes, hashFileWithBuffer)
}

func verifyTreeWithHasher(root, wantSHA string, wantCount int, wantBytes int64, hash func(string, []byte) (string, error)) error {
	// Bound outstanding opens on first use. Each job owns a stable entry;
	// only the walking goroutine appends to the slice or updates totals.
	const workers = 8
	var entries []*treeEntry
	jobs := make(chan *treeEntry, workers)
	var group sync.WaitGroup
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	for range workers {
		group.Go(func() {
			buf := make([]byte, 256*1024)
			for e := range jobs {
				sum, err := hash(filepath.Join(root, e.rel), buf)
				if err != nil {
					cancel(err)
					return
				}
				e.hash = sum
			}
		})
	}
	var total int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("运行时不接受符号链接: %s", relSlash)
		}
		if d.IsDir() {
			return nil
		}
		if relSlash == runtimeManifestName {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("运行时不接受非普通文件: %s", relSlash)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		e := &treeEntry{rel: relSlash, size: info.Size()}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case jobs <- e:
			entries = append(entries, e)
			total += e.size
			return nil
		}
	})
	close(jobs)
	group.Wait()
	if err != nil {
		return err
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	// Completion order cannot affect the canonical manifest digest.
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	h := sha256.New()
	for _, e := range entries {
		fmt.Fprintf(h, "%s  %d  %s\n", e.hash, e.size, e.rel)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != wantSHA || len(entries) != wantCount || total != wantBytes {
		return fmt.Errorf("目录树摘要不符: got sha=%s files=%d bytes=%d, want sha=%s files=%d bytes=%d", got, len(entries), total, wantSHA, wantCount, wantBytes)
	}
	return nil
}

func verifyNodeVersion(ctx context.Context, src PiSource) error {
	if src.Kind != "bundled" {
		return nil
	}
	if src.NodeVersion == "" {
		return errors.New("内置 Pi 运行时缺少 Node 版本")
	}
	wantVer := strings.TrimPrefix(src.NodeVersion, "v")
	cacheable := src.manifestSHA != "" || src.manifest.Node.SHA256 != ""
	key := nodeVersionCacheKey{
		bin:         src.Bin,
		manifestSHA: src.manifestSHA,
		nodeSHA:     src.manifest.Node.SHA256,
		wantVersion: wantVer,
	}
	if cacheable {
		if _, ok := nodeVersionCache.Load(key); ok {
			return nil
		}
		nodeVersionFlightMu.Lock()
		if f, ok := nodeVersionFlights[key]; ok {
			nodeVersionFlightMu.Unlock()
			select {
			case <-f.done:
				return f.err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		f := &nodeVersionFlight{done: make(chan struct{})}
		nodeVersionFlights[key] = f
		nodeVersionFlightMu.Unlock()

		// Run the check with a background-derived 5s timeout so one caller's
		// cancellation does not poison other deduplicated waiters.
		err := runVerifyNodeVersion(context.Background(), src, wantVer)
		if err == nil {
			nodeVersionCache.Store(key, struct{}{})
		}
		f.err = err
		close(f.done)

		nodeVersionFlightMu.Lock()
		delete(nodeVersionFlights, key)
		nodeVersionFlightMu.Unlock()
		return err
	}
	return runVerifyNodeVersion(ctx, src, wantVer)
}

func runVerifyNodeVersion(ctx context.Context, src PiSource, wantVer string) error {
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(c, src.Bin, "--version")
	cmd.Env = minimalSystemEnv(src)
	hideConsoleWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("内置 Node 版本检查失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	got := strings.TrimPrefix(strings.TrimSpace(string(out)), "v")
	if got != wantVer {
		return fmt.Errorf("内置 Node 版本不匹配: got=%q want=%q", got, src.NodeVersion)
	}
	return nil
}

func minimalSystemEnv(src PiSource) []string {
	m := map[string]string{"PATH": filepath.Dir(src.Bin)}
	for _, k := range []string{"SystemRoot", "WINDIR", "COMSPEC", "PATHEXT", "OS", "SystemDrive"} {
		if v := os.Getenv(k); v != "" {
			m[k] = v
		}
	}
	return envMapSlice(m)
}

func envMapSlice(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}
