//go:build windows && amd64

package main

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	webViewRoot     = `Microsoft\EdgeWebView\Application`
	webViewOverride = "WEBVIEW2_BROWSER_EXECUTABLE_FOLDER"
)

// Mirror mygo v0.10.0's 32-bit EdgeUpdate view. Never override an explicit
// choice, a working channel or a per-user installation. Only repair a stale
// machine Evergreen path for this window, without changing the registry.
func prepareWebView() func() {
	noop := func() {}
	if _, set := os.LookupEnv(webViewOverride); set {
		return noop
	}
	var stale string
	for i, id := range []string{
		"{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}",
		"{2CD8A007-E189-409D-A2C8-9AF4EF3C72AA}",
		"{0D50BFEC-CD6A-4F9A-964C-C7416E3ACB10}",
		"{65C35B14-6C1D-4122-AC46-7148CC9D6497}",
	} {
		for _, hive := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
			k, err := registry.OpenKey(hive, `SOFTWARE\Microsoft\EdgeUpdate\ClientState\`+id, registry.QUERY_VALUE|registry.WOW64_32KEY)
			if err != nil {
				if err == registry.ErrNotExist {
					continue
				}
				return noop
			}
			path, _, err := k.GetStringValue("EBWebView")
			k.Close()
			if err == registry.ErrNotExist || (err == nil && path == "") {
				continue
			}
			if err != nil {
				return noop
			}
			if i != 0 || hive != registry.LOCAL_MACHINE || hasWebView(path) {
				return noop
			}
			stale = path
		}
	}
	if stale == "" {
		return noop
	}
	pf, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX86, 0)
	if err != nil {
		return noop
	}
	dir := replacementWebView(filepath.Join(pf, webViewRoot), stale, verifiedComponent)
	if dir == "" || os.Setenv(webViewOverride, dir) != nil {
		return noop
	}
	return func() { os.Unsetenv(webViewOverride) }
}

func webViewFiles(dir string) [2]string {
	return [2]string{filepath.Join(dir, "msedgewebview2.exe"), filepath.Join(dir, `EBWebView\x64\EmbeddedBrowserWebView.dll`)}
}

func hasWebView(dir string) bool {
	for _, p := range webViewFiles(dir) {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}

func versionParts(s string) []uint16 {
	fields := strings.Split(s, ".")
	if len(fields) != 4 {
		return nil
	}
	var v []uint16
	for _, f := range fields {
		n, err := strconv.ParseUint(f, 10, 16)
		if err != nil || strconv.FormatUint(n, 10) != f {
			return nil
		}
		v = append(v, uint16(n))
	}
	return v
}

// Only inspect the fixed machine installation directory, never PATH or
// writable app/data directories. Reject redirected ancestors and components.
func plainPath(p string) bool {
	for {
		wide, err := windows.UTF16PtrFromString(p)
		if err != nil {
			return false
		}
		a, err := windows.GetFileAttributes(wide)
		if err != nil || a&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return false
		}
		parent := filepath.Dir(p)
		if parent == p {
			return true
		}
		p = parent
	}
}

func replacementWebView(root, stale string, verify func(string, string) bool) string {
	best := versionParts(filepath.Base(stale))
	if best == nil || !strings.EqualFold(filepath.Dir(stale), root) || hasWebView(stale) || !plainPath(root) {
		return ""
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	name := ""
	for _, e := range entries {
		if v := versionParts(e.Name()); slices.Compare(v, best) > 0 {
			best, name = v, e.Name()
		}
	}
	if name == "" {
		return ""
	}
	dir := filepath.Join(root, name)
	for _, p := range webViewFiles(dir) {
		if !plainPath(p) || !verify(p, name) {
			return ""
		}
	}
	return dir
}

// CRYPT_PROVIDER_SGNR (wintrust.h); pChainContext belongs to the verified
// signature, not an arbitrary certificate embedded in the PE file.
type trustSigner struct {
	size           uint32
	verifiedAt     windows.Filetime
	certs          uint32
	certChain      uintptr
	signerType     uint32
	signer         uintptr
	code, counters uint32
	counterSigners uintptr
	chain          *windows.CertChainContext
}

func verifiedComponent(path, version string) bool {
	wide, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	file := windows.WinTrustFileInfo{FilePath: wide}
	file.Size = uint32(unsafe.Sizeof(file))
	data := windows.WinTrustData{
		UIChoice:                        windows.WTD_UI_NONE,
		RevocationChecks:                windows.WTD_REVOKE_NONE,
		UnionChoice:                     windows.WTD_CHOICE_FILE,
		FileOrCatalogOrBlobOrSgnrOrCert: unsafe.Pointer(&file),
		StateAction:                     windows.WTD_STATEACTION_VERIFY,
		ProvFlags:                       windows.WTD_CACHE_ONLY_URL_RETRIEVAL,
	}
	data.Size = uint32(unsafe.Sizeof(data))
	action := windows.WINTRUST_ACTION_GENERIC_VERIFY_V2
	defer func() { data.StateAction = windows.WTD_STATEACTION_CLOSE; windows.WinVerifyTrustEx(0, &action, &data) }()
	if windows.WinVerifyTrustEx(0, &action, &data) != nil || data.StateData == 0 {

		return false
	}
	dll := windows.NewLazySystemDLL("wintrust.dll")
	provider, _, _ := dll.NewProc("WTHelperProvDataFromStateData").Call(uintptr(data.StateData))
	if provider == 0 {
		return false
	}
	address, _, _ := dll.NewProc("WTHelperGetProvSignerFromChain").Call(provider, 0, 0, 0)
	var signer trustSigner
	if address == 0 || windows.ReadProcessMemory(windows.CurrentProcess(), address, (*byte)(unsafe.Pointer(&signer)), unsafe.Sizeof(signer), nil) != nil {
		return false
	}
	if signer.size < uint32(unsafe.Sizeof(signer)) || signer.code != 0 || signer.chain == nil {
		return false
	}
	var params windows.CertChainPolicyPara
	params.Size = uint32(unsafe.Sizeof(params))
	// Production Microsoft application roots only (wincrypt.h). No test or flight roots.
	const checkApplicationRoot, disableFlightRoot = 0x00020000, 0x00040000
	params.Flags = checkApplicationRoot | disableFlightRoot
	var status windows.CertChainPolicyStatus
	status.Size = uint32(unsafe.Sizeof(status))
	chain := signer.chain
	if windows.CertVerifyCertificateChainPolicy(windows.CERT_CHAIN_POLICY_MICROSOFT_ROOT, chain, &params, &status) != nil || status.Error != 0 || chain.ChainCount == 0 {
		return false
	}
	simple := *chain.Chains
	if simple.NumElements == 0 {
		return false
	}
	leaf := (*simple.Elements).CertContext
	cert, err := x509.ParseCertificate(unsafe.Slice(leaf.EncodedCert, leaf.Length))
	if err != nil || cert.Subject.CommonName != "Microsoft Corporation" {
		return false
	}
	return matchesVersion(path, version)
}

func matchesVersion(path, version string) bool {
	size, err := windows.GetFileVersionInfoSize(path, nil)
	if err != nil || size == 0 || size > 1<<20 {
		return false
	}
	buf := make([]byte, size)
	block := unsafe.Pointer(&buf[0])
	if windows.GetFileVersionInfo(path, 0, size, block) != nil {
		return false
	}
	var info *windows.VS_FIXEDFILEINFO
	if windows.VerQueryValue(block, `\`, unsafe.Pointer(&info), &size) != nil || size < uint32(unsafe.Sizeof(*info)) || info.Signature != 0xfeef04bd {
		return false
	}
	return slices.Equal(versionParts(version), []uint16{uint16(info.FileVersionMS >> 16), uint16(info.FileVersionMS), uint16(info.FileVersionLS >> 16), uint16(info.FileVersionLS)})
}
