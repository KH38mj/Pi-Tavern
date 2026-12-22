package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

const testPaletteHarbor = `{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`

func TestParsePaletteAcceptsValidFixture(t *testing.T) {
	got, err := ParsePalette([]byte(testPaletteHarbor))
	if err != nil {
		t.Fatal(err)
	}
	if got.APIVersion != 1 || got.ID != "harbor" || got.Name != "港湾" || got.Version != "1.0.0" ||
		got.Resources.Dark != "#81C4EA" || got.Resources.Light != "#225785" {
		t.Fatalf("unexpected palette: %+v", got)
	}
	// Boundary ids and names remain valid.
	boundary := `{"apiVersion":1,"id":"a` + strings.Repeat("b", 31) + `","name":"港口 A-1 测试","version":"12.0.999","resources":{"dark":"#81C4EA","light":"#225785"}}`
	if _, err := ParsePalette([]byte(boundary)); err != nil {
		t.Fatalf("boundary palette rejected: %v", err)
	}
}

func TestParsePaletteRejectsInvalidBytesAndJSON(t *testing.T) {
	long := `{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"},"pad":"` + strings.Repeat("x", 4096) + `"}`
	cases := map[string][]byte{
		"empty":           []byte(""),
		"only whitespace": []byte(" \n\t"),
		"oversized":       []byte(long),
		"utf8-bom":        append([]byte{0xEF, 0xBB, 0xBF}, []byte(testPaletteHarbor)...),
		"invalid-utf8":    append([]byte(`{"apiVersion":1,"id":"harbor","name":"`), 0xFF, 0xFE, '"'),
		"trailing":        []byte(testPaletteHarbor + `{}`),
		"trailing-comma":  []byte(`{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785",}}`),
		"duplicate-top":   []byte(`{"apiVersion":1,"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`),
		"duplicate-res":   []byte(`{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","dark":"#81C4EA","light":"#225785"}}`),
		"unknown-top":     []byte(`{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","css":"body{}","resources":{"dark":"#81C4EA","light":"#225785"}}`),
		"unknown-res":     []byte(`{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785","url":"http://x"}}`),
		"case-variant":    []byte(`{"apiVersion":1,"ID":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`),
		"case-res":        []byte(`{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","Resources":{"dark":"#81C4EA","light":"#225785"}}`),
		"null-root":       []byte(`null`),
		"array-root":      []byte(`[]`),
		"null-field":      []byte(`{"apiVersion":1,"id":"harbor","name":null,"version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`),
		"null-color":      []byte(`{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":null,"light":"#225785"}}`),
		"missing-name":    []byte(`{"apiVersion":1,"id":"harbor","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`),
		"missing-light":   []byte(`{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA"}}`),
		"missing-res":     []byte(`{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0"}`),
		"resources-null":  []byte(`{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":null}`),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParsePalette(raw); err == nil {
				t.Fatalf("expected rejection for %s", name)
			}
		})
	}
}

func TestParsePaletteRejectsInvalidFieldValues(t *testing.T) {
	base := testPaletteHarbor
	cases := map[string]string{
		"api-version-2":        strings.Replace(base, `"apiVersion":1`, `"apiVersion":2`, 1),
		"api-version-string":   strings.Replace(base, `"apiVersion":1`, `"apiVersion":"1"`, 1),
		"api-version-float":    strings.Replace(base, `"apiVersion":1`, `"apiVersion":1.0`, 1),
		"api-version-exp":      strings.Replace(base, `"apiVersion":1`, `"apiVersion":1e0`, 1),
		"api-version-null":     strings.Replace(base, `"apiVersion":1`, `"apiVersion":null`, 1),
		"id-uppercase":         strings.Replace(base, `"harbor"`, `"Harbor"`, 1),
		"id-digit-start":       strings.Replace(base, `"harbor"`, `"1harbor"`, 1),
		"id-underscore":        strings.Replace(base, `"harbor"`, `"har_bor"`, 1),
		"id-too-long":          strings.Replace(base, `"harbor"`, `"`+strings.Repeat("a", 33)+`"`, 1),
		"id-reserved-dark":     strings.Replace(base, `"harbor"`, `"dark"`, 1),
		"id-reserved-light":    strings.Replace(base, `"harbor"`, `"light"`, 1),
		"id-reserved-cassette": strings.Replace(base, `"harbor"`, `"cassette"`, 1),
		"id-reserved-crimson":  strings.Replace(base, `"harbor"`, `"crimson"`, 1),
		"id-reserved-sky":      strings.Replace(base, `"harbor"`, `"sky"`, 1),
		"id-reserved-default":  strings.Replace(base, `"harbor"`, `"default"`, 1),
		"name-empty":           strings.Replace(base, `"港湾"`, `""`, 1),
		"name-leading-space":   strings.Replace(base, `"港湾"`, `" 港湾"`, 1),
		"name-trailing-space":  strings.Replace(base, `"港湾"`, `"港湾 "`, 1),
		"name-too-long":        strings.Replace(base, `"港湾"`, `"`+strings.Repeat("港", 33)+`"`, 1),
		"name-underscore":      strings.Replace(base, `"港湾"`, `"港_湾"`, 1),
		"name-html":            strings.Replace(base, `"港湾"`, `"<script>"`, 1),
		"name-url":             strings.Replace(base, `"港湾"`, `"http://evil"`, 1),
		"name-emoji":           strings.Replace(base, `"港湾"`, `"港湾🌊"`, 1),
		"name-tab":             strings.Replace(base, `"港湾"`, `"港\t湾"`, 1),
		"version-two-parts":    strings.Replace(base, `"1.0.0"`, `"1.0"`, 1),
		"version-four-parts":   strings.Replace(base, `"1.0.0"`, `"1.0.0.0"`, 1),
		"version-big-part":     strings.Replace(base, `"1.0.0"`, `"1234.0.0"`, 1),
		"version-suffix":       strings.Replace(base, `"1.0.0"`, `"1.0.0-beta"`, 1),
		"version-empty-part":   strings.Replace(base, `"1.0.0"`, `"1..0"`, 1),
		"version-letters":      strings.Replace(base, `"1.0.0"`, `"1.a.0"`, 1),
		"color-no-hash":        strings.Replace(base, `"#81C4EA"`, `"81C4EA"`, 1),
		"color-short":          strings.Replace(base, `"#81C4EA"`, `"#81C"`, 1),
		"color-long":           strings.Replace(base, `"#81C4EA"`, `"#81C4EAFF"`, 1),
		"color-nonhex":         strings.Replace(base, `"#81C4EA"`, `"#81C4EZ"`, 1),
		"color-css":            strings.Replace(base, `"#81C4EA"`, `"#81C4EA;body{display:none}"`, 1),
		"color-url":            strings.Replace(base, `"#81C4EA"`, `"url(http://evil/x.png)"`, 1),
		"color-path":           strings.Replace(base, `"#81C4EA"`, `"../../secret"`, 1),
		"contrast-dark-low":    strings.Replace(base, `"#81C4EA"`, `"#1f1c19"`, 1),
		"contrast-light-low":   strings.Replace(base, `"#225785"`, `"#81C4EA"`, 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParsePalette([]byte(raw)); err == nil {
				t.Fatalf("expected rejection for %s", name)
			}
		})
	}
}

func installFixturePalette(t *testing.T, st *Store, rev int64, id string) PaletteState {
	t.Helper()
	raw := `{"apiVersion":1,"id":"` + id + `","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`
	p, err := ParsePalette([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	state, err := st.InstallPalette(context.Background(), rev, p)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestPaletteStateLifecycleAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "palettes.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	initial, err := st.Palettes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if initial.Revision != 0 || initial.Active != "" || initial.Packs == nil || len(initial.Packs) != 0 {
		t.Fatalf("unexpected default state: %+v", initial)
	}
	if raw := jsonString(t, initial); raw != `{"revision":0,"active":"","packs":[]}` {
		t.Fatalf("default state shape: %s", raw)
	}

	state := installFixturePalette(t, st, 0, "harbor")
	if state.Revision != 1 || state.Active != "" || len(state.Packs) != 1 || state.Packs[0].ID != "harbor" {
		t.Fatalf("install state: %+v", state)
	}
	if _, err := st.InstallPalette(ctx, 1, state.Packs[0]); err != ErrPaletteExists {
		t.Fatalf("duplicate install err=%v", err)
	}
	if after, _ := st.Palettes(ctx); after.Revision != 1 || len(after.Packs) != 1 {
		t.Fatalf("duplicate install mutated state: %+v", after)
	}
	if _, err := st.SelectPalette(ctx, 1, "missing"); err != ErrPaletteNotFound {
		t.Fatalf("select missing err=%v", err)
	}
	state, err = st.SelectPalette(ctx, 1, "harbor")
	if err != nil || state.Revision != 2 || state.Active != "harbor" {
		t.Fatalf("select state=%+v err=%v", state, err)
	}
	if _, err := st.SelectPalette(ctx, 1, ""); err != ErrPaletteRevisionConflict {
		t.Fatalf("stale select err=%v", err)
	}
	st.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	reopened, err := st.Palettes(ctx)
	if err != nil || reopened.Revision != 2 || reopened.Active != "harbor" || len(reopened.Packs) != 1 || reopened.Packs[0].Name != "港湾" {
		t.Fatalf("reopened state=%+v err=%v", reopened, err)
	}
	state, err = st.SelectPalette(ctx, 2, "")
	if err != nil || state.Revision != 3 || state.Active != "" {
		t.Fatalf("reset active state=%+v err=%v", state, err)
	}
	state, err = st.SelectPalette(ctx, 3, "harbor")
	if err != nil {
		t.Fatal(err)
	}
	state, err = st.RemovePalette(ctx, state.Revision, "harbor")
	if err != nil || state.Revision != 5 || state.Active != "" || len(state.Packs) != 0 {
		t.Fatalf("remove active state=%+v err=%v", state, err)
	}
	if _, err := st.RemovePalette(ctx, 5, "harbor"); err != ErrPaletteNotFound {
		t.Fatalf("remove missing err=%v", err)
	}
}

func TestPaletteStateLimitAndCorruptFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "palettes.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	rev := int64(0)
	for i := 0; i < 12; i++ {
		p, err := ParsePalette([]byte(`{"apiVersion":1,"id":"pack-` + string(rune('a'+i)) + `","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`))
		if err != nil {
			t.Fatal(err)
		}
		state, err := st.InstallPalette(ctx, rev, p)
		if err != nil {
			t.Fatalf("install %d: %v", i, err)
		}
		rev = state.Revision
	}
	extra, err := ParsePalette([]byte(testPaletteHarbor))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InstallPalette(ctx, rev, extra); err != ErrPaletteLimit {
		t.Fatalf("13th install err=%v", err)
	}
	if state, _ := st.Palettes(ctx); state.Revision != 12 || len(state.Packs) != 12 {
		t.Fatalf("limit failure mutated state: %+v", state)
	}

	// A corrupted stored value falls back to the default state and can be saved again.
	if _, err := st.db.ExecContext(ctx, `UPDATE app_settings SET value=? WHERE key='palettes'`, `{"revision":-4,"active":"ghost","packs":[{"apiVersion":9}]}`); err != nil {
		t.Fatal(err)
	}
	fallback, err := st.Palettes(ctx)
	if err != nil || fallback.Revision != 0 || fallback.Active != "" || len(fallback.Packs) != 0 {
		t.Fatalf("corrupt fallback=%+v err=%v", fallback, err)
	}
	state, err := st.InstallPalette(ctx, 0, extra)
	if err != nil || state.Revision != 1 || len(state.Packs) != 1 {
		t.Fatalf("save after corrupt=%+v err=%v", state, err)
	}
	// Invalid JSON stored value behaves the same way.
	if _, err := st.db.ExecContext(ctx, `UPDATE app_settings SET value='not-json' WHERE key='palettes'`); err != nil {
		t.Fatal(err)
	}
	if fallback, err := st.Palettes(ctx); err != nil || fallback.Revision != 0 || fallback.Packs == nil {
		t.Fatalf("invalid json fallback=%+v err=%v", fallback, err)
	}
}

func TestPaletteSaveFailureKeepsPreviousState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "palettes.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	state := installFixturePalette(t, st, 0, "harbor")
	before := jsonString(t, state)
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER reject_palette_write BEFORE INSERT ON app_settings WHEN NEW.key='palettes' BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER reject_palette_update BEFORE UPDATE ON app_settings WHEN NEW.key='palettes' BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	next, err := ParsePalette([]byte(strings.Replace(testPaletteHarbor, `"harbor"`, `"harbor2"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InstallPalette(ctx, state.Revision, next); err == nil {
		t.Fatal("expected injected save failure")
	}
	after, err := st.Palettes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if jsonString(t, after) != before {
		t.Fatalf("failed save changed state: before=%s after=%s", before, jsonString(t, after))
	}
}

func TestPaletteConcurrentCAS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "palettes.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	state := installFixturePalette(t, st, 0, "harbor")
	pack, err := ParsePalette([]byte(strings.Replace(testPaletteHarbor, `"harbor"`, `"harbor2"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	const workers = 12
	results := make(chan error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		go func(i int) {
			<-start
			if i%2 == 0 {
				_, err := st.SelectPalette(ctx, state.Revision, "harbor")
				results <- err
				return
			}
			_, err = st.InstallPalette(ctx, state.Revision, pack)
			results <- err
		}(i)
	}
	close(start)
	success := 0
	conflicts := 0
	for i := 0; i < workers; i++ {
		switch err := <-results; err {
		case nil:
			success++
		case ErrPaletteRevisionConflict:
			conflicts++
		default:
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if success != 1 || conflicts != workers-1 {
		t.Fatalf("success=%d conflicts=%d", success, conflicts)
	}
	final, err := st.Palettes(ctx)
	if err != nil || final.Revision != state.Revision+1 {
		t.Fatalf("final=%+v err=%v", final, err)
	}
}

func jsonString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
