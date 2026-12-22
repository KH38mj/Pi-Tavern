package webui

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

const maxPaletteRequestBytes = 8192

func handleGetPalettes(w http.ResponseWriter, r *http.Request, st *store.Store) {
	state, err := st.Palettes(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "palette settings unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func handlePostPalettes(w http.ResponseWriter, r *http.Request, st *store.Store) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPaletteRequestBytes))
	if err != nil || len(data) == 0 || !utf8.Valid(data) || bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		writePaletteError(w, http.StatusBadRequest, "invalid palette request")
		return
	}
	request, err := decodeStrictPaletteRequestJSON(data)
	if err != nil {
		writePaletteError(w, http.StatusBadRequest, "invalid palette request")
		return
	}
	action, ok := request["action"].(string)
	if !ok {
		writePaletteError(w, http.StatusBadRequest, "invalid palette request")
		return
	}
	switch action {
	case "preview":
		if !hasExactPaletteKeys(request, "action", "pack") {
			writePaletteError(w, http.StatusBadRequest, "invalid palette request")
			return
		}
		pack, err := parsePaletteRequestPack(request["pack"])
		if err != nil {
			writePaletteError(w, http.StatusBadRequest, "invalid palette")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"pack": pack})
	case "install":
		pack, revision, ok := parsePaletteMutationCommon(request)
		if !ok {
			writePaletteError(w, http.StatusBadRequest, "invalid palette request")
			return
		}
		state, err := st.InstallPalette(r.Context(), revision, pack)
		writePaletteResult(w, state, err)
	case "select":
		revision, id, ok := parsePaletteSelection(request)
		if !ok {
			writePaletteError(w, http.StatusBadRequest, "invalid palette request")
			return
		}
		state, err := st.SelectPalette(r.Context(), revision, id)
		writePaletteResult(w, state, err)
	case "remove":
		revision, id, ok := parsePaletteSelection(request)
		if !ok || id == "" {
			writePaletteError(w, http.StatusBadRequest, "invalid palette request")
			return
		}
		state, err := st.RemovePalette(r.Context(), revision, id)
		writePaletteResult(w, state, err)
	default:
		writePaletteError(w, http.StatusBadRequest, "invalid palette request")
	}
}

func parsePaletteMutationCommon(request map[string]any) (store.Palette, int64, bool) {
	if !hasExactPaletteKeys(request, "action", "revision", "pack") {
		return store.Palette{}, 0, false
	}
	revision, ok := parsePaletteRevision(request["revision"])
	if !ok {
		return store.Palette{}, 0, false
	}
	pack, err := parsePaletteRequestPack(request["pack"])
	if err != nil {
		return store.Palette{}, 0, false
	}
	return pack, revision, true
}

func parsePaletteSelection(request map[string]any) (int64, string, bool) {
	if !hasExactPaletteKeys(request, "action", "revision", "id") {
		return 0, "", false
	}
	revision, ok := parsePaletteRevision(request["revision"])
	if !ok {
		return 0, "", false
	}
	id, ok := request["id"].(string)
	return revision, id, ok
}

func parsePaletteRequestPack(value any) (store.Palette, error) {
	raw, ok := value.(json.RawMessage)
	if !ok {
		return store.Palette{}, store.ErrInvalidPalette
	}
	return store.ParsePalette(raw)
}

func parsePaletteRevision(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	text := string(number)
	if text == "" || (len(text) > 1 && text[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
	}
	revision, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, false
	}
	return revision, true
}

func writePaletteResult(w http.ResponseWriter, state store.PaletteState, err error) {
	if err == nil {
		writeJSON(w, http.StatusOK, state)
		return
	}
	switch {
	case errors.Is(err, store.ErrInvalidPalette):
		writePaletteError(w, http.StatusBadRequest, "invalid palette")
	case errors.Is(err, store.ErrPaletteRevisionConflict):
		writePaletteError(w, http.StatusConflict, "palette revision conflict")
	case errors.Is(err, store.ErrPaletteExists):
		writePaletteError(w, http.StatusConflict, "palette id already exists")
	case errors.Is(err, store.ErrPaletteLimit):
		writePaletteError(w, http.StatusBadRequest, "palette limit reached")
	case errors.Is(err, store.ErrPaletteNotFound):
		writePaletteError(w, http.StatusNotFound, "palette not found")
	default:
		writePaletteError(w, http.StatusInternalServerError, "palette settings unavailable")
	}
}

func writePaletteError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": message})
}

func hasExactPaletteKeys(object map[string]any, keys ...string) bool {
	if len(object) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, ok := object[key]; !ok {
			return false
		}
	}
	return true
}

// Decode only the envelope. Keep the original pack bytes for the size limit
// and for duplicate-key and literal version checks in store.ParsePalette.
func decodeStrictPaletteRequestJSON(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil, store.ErrInvalidPalette
	}
	request := make(map[string]any)
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok {
			return nil, store.ErrInvalidPalette
		}
		if _, dup := request[key]; dup {
			return nil, store.ErrInvalidPalette
		}
		if key == "pack" {
			var pack json.RawMessage
			if err := dec.Decode(&pack); err != nil {
				return nil, err
			}
			request[key] = pack
			continue
		}
		value, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch value.(type) {
		case string, json.Number:
			request[key] = value
		default:
			return nil, store.ErrInvalidPalette
		}
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, store.ErrInvalidPalette
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, store.ErrInvalidPalette
	}
	return request, nil
}
