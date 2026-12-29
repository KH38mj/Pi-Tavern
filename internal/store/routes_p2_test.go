package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestP2SelectRouteRejectsUnknownModelOnCustomRoute(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "p2_routes.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}

	routeA, cfgVer, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Custom A",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18081/v1",
		AuthMode:      AuthModeRequired,
		DefaultModel:  "m1",
		Models: []CustomModelSpec{
			{ID: "m1", Name: "Model 1"},
			{ID: "org/sub/m2", Name: "Scoped Model", Vision: false, MaxOutput: 4096},
		},
		APIKey: "sk-test-a",
	})
	if err != nil {
		t.Fatalf("CreateRoute A: %v", err)
	}

	// Selecting a declared model succeeds.
	selRes, err := st.SelectRoute(ctx, SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       routeA.RouteID,
		ModelID:       "m1",
	})
	if err != nil {
		t.Fatalf("SelectRoute m1: %v", err)
	}
	cfgVer = selRes.ConfigVersion

	// Selecting an opaque model ID containing slashes succeeds.
	selRes, err = st.SelectRoute(ctx, SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       routeA.RouteID,
		ModelID:       "org/sub/m2",
	})
	if err != nil {
		t.Fatalf("SelectRoute org/sub/m2: %v", err)
	}
	cfgVer = selRes.ConfigVersion

	// Selecting an undeclared model on a custom route fails with ErrModelNotFound and does not bump configVersion.
	if _, err := st.SelectRoute(ctx, SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       routeA.RouteID,
		ModelID:       "does-not-exist",
	}); !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("SelectRoute unknown model: got err=%v, want ErrModelNotFound", err)
	}

	// Explicit summary selection with unknown model also fails with ErrModelNotFound.
	if _, err := st.SelectRoute(ctx, SelectRouteInput{
		ConfigVersion:  cfgVer,
		SummaryMode:    "explicit",
		SummaryRouteID: routeA.RouteID,
		SummaryModelID: "unknown-summary-model",
	}); !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("SelectRoute unknown summary model: got err=%v, want ErrModelNotFound", err)
	}

	after, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState after: %v", err)
	}
	if after.ConfigVersion != cfgVer {
		t.Fatalf("configVersion changed on failed select: got %d, want %d", after.ConfigVersion, cfgVer)
	}
	if after.ActiveSelection.ModelID != "org/sub/m2" {
		t.Fatalf("active model changed on failed select: got %q", after.ActiveSelection.ModelID)
	}
}

func TestP2DeclaredModelHelpersAndVerifiedDisplayName(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "p2_helpers.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}

	route, cfgVer, err := st.CreateRoute(ctx, CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Loopback Display",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18082/v1",
		AuthMode:      AuthModeNone,
		DefaultModel:  "default-m",
		Models: []CustomModelSpec{
			{ID: "org/text-only", Vision: false, MaxOutput: 2048},
		},
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	if _, err := st.SelectRoute(ctx, SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       route.RouteID,
		ModelID:       "org/text-only",
	}); err != nil {
		t.Fatalf("SelectRoute: %v", err)
	}

	if got := route.DeclaredModelCount(); got != 2 {
		t.Fatalf("DeclaredModelCount = %d, want 2", got)
	}
	if !route.HasDeclaredModel("default-m") || !route.HasDeclaredModel("org/text-only") || route.HasDeclaredModel("missing") {
		t.Fatalf("HasDeclaredModel mismatch on route view")
	}
	spec, ok := route.FindModelSpec("org/text-only")
	if !ok || spec.Vision != false || spec.MaxOutput != 2048 {
		t.Fatalf("FindModelSpec mismatch: ok=%v spec=%+v", ok, spec)
	}

	verified, err := st.VerifyRouteForOutbound(ctx, route.RouteID, &OutboundRouteSnapshot{
		RouteID:           route.RouteID,
		CredentialRef:     route.CredentialRef,
		CredentialVersion: route.CredentialVersion,
	}, true, true)
	if err != nil {
		t.Fatalf("VerifyRouteForOutbound: %v", err)
	}
	if verified.DisplayName != "Loopback Display" {
		t.Fatalf("verified.DisplayName = %q, want %q", verified.DisplayName, "Loopback Display")
	}
	if !verified.HasDeclaredModel("org/text-only") || verified.HasDeclaredModel("missing") {
		t.Fatalf("verified.HasDeclaredModel mismatch")
	}
	vSpec, vExplicit, vOK := verified.FindModelSpec("org/text-only")
	if !vOK || !vExplicit || vSpec.Vision != false {
		t.Fatalf("verified.FindModelSpec mismatch: explicit=%v ok=%v spec=%+v", vExplicit, vOK, vSpec)
	}
}
