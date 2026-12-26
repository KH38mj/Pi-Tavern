package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/webui"
)

func resolveDefaultDataDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "./data"
	}
	exeDir := filepath.Dir(exe)
	if filepath.Base(exeDir) == "bin" {
		return filepath.Join(filepath.Dir(exeDir), "data")
	}
	// Avoid Temp dir during `go run`
	if filepath.Base(filepath.Dir(exeDir)) == "go-build" {
		return "./data"
	}
	return filepath.Join(exeDir, "data")
}

// resolveAllowLoopbackUpstream keeps explicit local LLM endpoints (Ollama/LM Studio on
// 127.0.0.1/::1) usable out of the box in desktop mode and loopback-bound --web dev mode.
// Non-loopback (LAN) binds stay blocked by default and require the explicit operator flag.
func resolveAllowLoopbackUpstream(webAddr string, explicit bool) bool {
	trimmed := strings.TrimSpace(webAddr)
	if trimmed == "" || isLoopbackListenAddr(trimmed) {
		return true
	}
	return explicit
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func main() {
	var (
		dataDir               = flag.String("data-dir", resolveDefaultDataDir(), "Isolated directory for SQLite DB, cards, sessions, and memories")
		webAddr               = flag.String("web", "", "Run in headless HTTP/LAN server mode (e.g. 127.0.0.1:4329 or 0.0.0.0:4329) instead of opening desktop window")
		webTokenFile          = flag.String("web-token-file", "", "Path to a file containing the operator auth token for --web mode (alternative to PI_TAVERN_WEB_TOKEN)")
		allowLoopbackUpstream = flag.Bool("allow-loopback-upstream", false, "Allow outbound LLM requests to loopback addresses (127.0.0.1/::1) on non-loopback --web binds; desktop and loopback --web binds allow loopback by default")
		benchScan             = flag.String("bench-scan", "", "Benchmark concurrent card scan + SQLite index on a directory and exit")
	)
	flag.Parse()

	dbPath := filepath.Join(*dataDir, "pi-tavern.db")
	st, err := store.Open(dbPath)
	if err != nil {
		log.Fatalf("open isolated store: %v", err)
	}
	defer st.Close()

	if *benchScan != "" {
		ctx := context.Background()
		summaries, stats, err := card.ScanDirectory(ctx, *benchScan, 0)
		if err != nil {
			log.Fatalf("scan directory: %v", err)
		}
		t0 := time.Now()
		if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
			log.Fatalf("upsert summaries: %v", err)
		}
		dbWriteMs := float64(time.Since(t0).Microseconds()) / 1000.0

		t1 := time.Now()
		listed, err := st.ListCards(ctx)
		if err != nil {
			log.Fatalf("list cards: %v", err)
		}
		dbReadMs := float64(time.Since(t1).Microseconds()) / 1000.0

		out, _ := json.MarshalIndent(map[string]any{
			"scanStats":     stats,
			"sqliteWriteMs": dbWriteMs,
			"sqliteReadMs":  dbReadMs,
			"shelfCount":    len(listed),
		}, "", "  ")
		fmt.Println(string(out))
		os.Exit(0)
	}

	allowLoopback := resolveAllowLoopbackUpstream(*webAddr, *allowLoopbackUpstream)

	// Headless / LAN Web Server Mode (automatically falls back to browser file/folder picker & drag-drop)
	if *webAddr != "" {
		webToken, err := resolveWebAuthToken(*webAddr, *webTokenFile, os.LookupEnv, os.Stderr)
		if err != nil {
			log.Fatalf("web auth configuration: %v", err)
		}
		// Never leave the operator token in the process environment where child processes could inherit it.
		_ = os.Unsetenv(envWebAuthToken)

		if *allowLoopbackUpstream && !isLoopbackListenAddr(*webAddr) {
			log.Printf("NOTICE: --allow-loopback-upstream explicitly enabled on non-loopback bind %q", *webAddr)
		}
		handler := webui.NewHandlerWithOptions(st, webui.Options{
			DataDir:               *dataDir,
			WebAuthToken:          webToken,
			AllowLoopbackUpstream: allowLoopback,
		})
		if c, ok := handler.(io.Closer); ok {
			defer c.Close()
		}
		log.Printf("Pi-Tavern listening on http://%s (isolated data: %s)", *webAddr, *dataDir)
		if err := http.ListenAndServe(*webAddr, handler); err != nil {
			log.Fatal(err)
		}
		return
	}

	// Native MyGo Desktop Mode (system WebView + native Win32/AppKit/GTK folder & file dialogs!)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatalf("bind loopback server: %v", err)
	}
	localURL := "http://" + ln.Addr().String()
	operator, err := webui.NewDesktopOperator(localURL)
	if err != nil {
		log.Fatal("desktop initialization failed")
	}
	var mainWin atomic.Pointer[mygo.Window]

	handler := webui.NewHandlerWithOptions(st, webui.Options{
		DataDir:               *dataDir,
		Operator:              operator,
		AllowLoopbackUpstream: allowLoopback,
		PickDirectory: func() (string, error) {
			paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
				Parent:      mainWin.Load(),
				Title:       "选择角色卡文件夹",
				ButtonLabel: "挂载目录",
				Directory:   true,
			})
			if err != nil {
				if errors.Is(err, mygo.ErrCanceled) {
					return "", nil
				}
				return "", err
			}
			if len(paths) == 0 {
				return "", nil
			}
			return paths[0], nil
		},
		PickFiles: func() ([]string, error) {
			paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
				Parent:      mainWin.Load(),
				Title:       "选择要导入的角色卡",
				ButtonLabel: "导入卡片",
				Multiple:    true,
				Filters: []mygo.FileFilter{
					{Name: "角色卡 (.png, .json, .charx)", Extensions: []string{"png", "json", "charx"}},
				},
			})
			if err != nil {
				if errors.Is(err, mygo.ErrCanceled) {
					return nil, nil
				}
				return nil, err
			}
			return paths, nil
		},
	})
	if c, ok := handler.(io.Closer); ok {
		defer c.Close()
	}

	go func() {
		_ = http.Serve(ln, handler)
	}()

	mygo.App.SetName("Pi-Tavern")
	mygo.App.SetVersion("0.1.0")
	mygo.App.OnWindowAllClosed(func() {
		mygo.App.Quit()
	})
	mygo.App.WhenReady(func() {
		defer prepareWebView()()
		w := mygo.NewWindow(mygo.WindowOptions{
			Page:            mygo.PageOptions{PreloadScript: operator.Preload()},
			Title:           "Pi-Tavern",
			URL:             localURL,
			Width:           1480,
			Height:          900,
			MinWidth:        960,
			MinHeight:       640,
			BackgroundColor: "#0d0d0f",
			StateKey:        "main",
		})
		mainWin.Store(w)
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
