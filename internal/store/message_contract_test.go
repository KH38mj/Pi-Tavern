package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const validMessageWriteJSON = `{"version":1,"sessionId":"s1","turnId":42,"candidateId":"cB","selectionEpoch":5,"operationId":"op7","baseRevision":7,"action":"message.replace","value":{"stat_data":{"coins":125}}}`

func TestDecodeMessageWriteAcceptsDocumentSample(t *testing.T) {
	m, err := DecodeMessageWrite([]byte(validMessageWriteJSON))
	if err != nil {
		t.Fatalf("valid write rejected: %v", err)
	}
	if m.Version != 1 || m.SessionID != "s1" || m.TurnID != 42 || m.CandidateID != "cB" ||
		m.SelectionEpoch != 5 || m.OperationID != "op7" || m.BaseRevision != 7 || m.Action != "message.replace" {
		t.Fatalf("unexpected decoded write: %+v", m)
	}
	if !strings.Contains(string(m.Value), `"coins":125`) {
		t.Fatalf("value not preserved: %s", m.Value)
	}
}

func TestDecodeMessageWriteAcceptsEphemeralAndShortIDs(t *testing.T) {
	for _, sess := range []string{"s1", "tmp_t1", "tmp_history_edit", "imp_123_1", "a-b.c:d"} {
		raw := strings.Replace(validMessageWriteJSON, `"sessionId":"s1"`, `"sessionId":"`+sess+`"`, 1)
		if _, err := DecodeMessageWrite([]byte(raw)); err != nil {
			t.Fatalf("session id %q rejected: %v", sess, err)
		}
	}
	init := strings.Replace(validMessageWriteJSON, `"action":"message.replace"`, `"action":"message.initialize"`, 1)
	init = strings.Replace(init, `"baseRevision":7`, `"baseRevision":0`, 1)
	if _, err := DecodeMessageWrite([]byte(init)); err != nil {
		t.Fatalf("initialize at revision 0 rejected: %v", err)
	}
}

func TestDecodeMessageWriteRejectsMalformedShapes(t *testing.T) {
	cases := map[string]string{
		"empty":            ``,
		"not object":       `[1,2]`,
		"null":             `null`,
		"string":           `"x"`,
		"trailing":         validMessageWriteJSON + `{}`,
		"unknown key":      strings.Replace(validMessageWriteJSON, `"operationId":"op7"`, `"operationId":"op7","extra":1`, 1),
		"wrong case key":   strings.Replace(validMessageWriteJSON, `"sessionId"`, `"SessionId"`, 1),
		"duplicate key":    strings.Replace(validMessageWriteJSON, `"operationId":"op7"`, `"operationId":"op7","operationId":"op8"`, 1),
		"missing session":  strings.Replace(validMessageWriteJSON, `"sessionId":"s1",`, ``, 1),
		"missing value":    strings.Replace(validMessageWriteJSON, `,"value":{"stat_data":{"coins":125}}`, ``, 1),
		"missing action":   strings.Replace(validMessageWriteJSON, `"action":"message.replace",`, ``, 1),
		"version zero":     strings.Replace(validMessageWriteJSON, `"version":1`, `"version":0`, 1),
		"version two":      strings.Replace(validMessageWriteJSON, `"version":1`, `"version":2`, 1),
		"version string":   strings.Replace(validMessageWriteJSON, `"version":1`, `"version":"1"`, 1),
		"version float":    strings.Replace(validMessageWriteJSON, `"version":1`, `"version":1.0`, 1),
		"turn zero":        strings.Replace(validMessageWriteJSON, `"turnId":42`, `"turnId":0`, 1),
		"turn negative":    strings.Replace(validMessageWriteJSON, `"turnId":42`, `"turnId":-1`, 1),
		"turn float":       strings.Replace(validMessageWriteJSON, `"turnId":42`, `"turnId":42.0`, 1),
		"turn string":      strings.Replace(validMessageWriteJSON, `"turnId":42`, `"turnId":"42"`, 1),
		"epoch zero":       strings.Replace(validMessageWriteJSON, `"selectionEpoch":5`, `"selectionEpoch":0`, 1),
		"epoch negative":   strings.Replace(validMessageWriteJSON, `"selectionEpoch":5`, `"selectionEpoch":-1`, 1),
		"base negative":    strings.Replace(validMessageWriteJSON, `"baseRevision":7`, `"baseRevision":-1`, 1),
		"base float":       strings.Replace(validMessageWriteJSON, `"baseRevision":7`, `"baseRevision":7.0`, 1),
		"empty session":    strings.Replace(validMessageWriteJSON, `"sessionId":"s1"`, `"sessionId":""`, 1),
		"space session":    strings.Replace(validMessageWriteJSON, `"sessionId":"s1"`, `"sessionId":" s1"`, 1),
		"slash session":    strings.Replace(validMessageWriteJSON, `"sessionId":"s1"`, `"sessionId":"a/b"`, 1),
		"long session":     strings.Replace(validMessageWriteJSON, `"sessionId":"s1"`, `"sessionId":"`+strings.Repeat("a", 129)+`"`, 1),
		"empty candidate":  strings.Replace(validMessageWriteJSON, `"candidateId":"cB"`, `"candidateId":""`, 1),
		"bad candidate":    strings.Replace(validMessageWriteJSON, `"candidateId":"cB"`, `"candidateId":"c B"`, 1),
		"empty operation":  strings.Replace(validMessageWriteJSON, `"operationId":"op7"`, `"operationId":""`, 1),
		"bad operation":    strings.Replace(validMessageWriteJSON, `"operationId":"op7"`, `"operationId":"op\u00007"`, 1),
		"action unknown":   strings.Replace(validMessageWriteJSON, `"action":"message.replace"`, `"action":"message.patch"`, 1),
		"action empty":     strings.Replace(validMessageWriteJSON, `"action":"message.replace"`, `"action":""`, 1),
		"value null":       strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `null`, 1),
		"value array":      strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `[1]`, 1),
		"value string":     strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `"x"`, 1),
		"value number":     strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `1`, 1),
		"value dup key":    strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `{"a":1,"a":2}`, 1),
		"value proto":      strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `{"__proto__":{"x":1}}`, 1),
		"value proto deep": strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `{"a":[{"constructor":{"x":1}}]}`, 1),
		"value prototype":  strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `{"prototype":1}`, 1),
		"value proto case": strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `{"__PROTO__":1}`, 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeMessageWrite([]byte(raw)); !errors.Is(err, ErrMessageShape) {
				t.Fatalf("expected ErrMessageShape, got %v", err)
			}
		})
	}
}

func TestDecodeMessageWriteRejectsInvalidUTF8AndBOM(t *testing.T) {
	bad := []byte(strings.Replace(validMessageWriteJSON, `"s1"`, "\"s\xff\"", 1))
	if _, err := DecodeMessageWrite(bad); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("invalid utf8: expected ErrMessageShape, got %v", err)
	}
	bom := append([]byte{0xEF, 0xBB, 0xBF}, []byte(validMessageWriteJSON)...)
	if _, err := DecodeMessageWrite(bom); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("bom: expected ErrMessageShape, got %v", err)
	}
}

func nestedValueJSON(depth int) string {
	return strings.Repeat(`{"a":`, depth) + `1` + strings.Repeat(`}`, depth)
}

func TestDecodeMessageWriteDepthLimit(t *testing.T) {
	ok := strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, nestedValueJSON(32), 1)
	if _, err := DecodeMessageWrite([]byte(ok)); err != nil {
		t.Fatalf("depth 32 rejected: %v", err)
	}
	tooDeep := strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, nestedValueJSON(33), 1)
	if _, err := DecodeMessageWrite([]byte(tooDeep)); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("depth 33: expected ErrMessageShape, got %v", err)
	}
}

func TestDecodeMessageWriteSizeLimit(t *testing.T) {
	cut := strings.Index(validMessageWriteJSON, `{"stat_data"`)
	head := validMessageWriteJSON[:cut]
	limit := 256 * 1024
	makeValue := func(n int) string {
		prefix := `{"s":"`
		suffix := `"}`
		return prefix + strings.Repeat("a", n-len(prefix)-len(suffix)) + suffix
	}
	exact := makeValue(limit)
	if len(exact) != limit {
		t.Fatalf("bad fixture length %d", len(exact))
	}
	if _, err := DecodeMessageWrite([]byte(head + exact + `}`)); err != nil {
		t.Fatalf("exact value limit rejected: %v", err)
	}
	over := makeValue(limit + 1)
	if _, err := DecodeMessageWrite([]byte(head + over + `}`)); !errors.Is(err, ErrMessageShape) {
		t.Fatalf("over value limit: expected ErrMessageShape, got %v", err)
	}
}
func TestMessageWriteFingerprintCanonicalAndPrecise(t *testing.T) {
	a, err := DecodeMessageWrite([]byte(validMessageWriteJSON))
	if err != nil {
		t.Fatal(err)
	}
	reordered := `{"value":{"stat_data":{"coins":125}},"action":"message.replace","baseRevision":7,"operationId":"op7","selectionEpoch":5,"candidateId":"cB","turnId":42,"sessionId":"s1","version":1}`
	b, err := DecodeMessageWrite([]byte(reordered))
	if err != nil {
		t.Fatal(err)
	}
	fa, err := a.Fingerprint()
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	if len(fa) != 64 {
		t.Fatalf("expected sha256 hex, got %q", fa)
	}
	fb, err := b.Fingerprint()
	if err != nil || fa != fb {
		t.Fatalf("key order changed fingerprint: %q vs %q err=%v", fa, fb, err)
	}
	nestedReordered := strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `{"stat_data":{"z":1,"a":2}}`, 1)
	nestedSorted := strings.Replace(validMessageWriteJSON, `{"stat_data":{"coins":125}}`, `{"stat_data":{"a":2,"z":1}}`, 1)
	c, _ := DecodeMessageWrite([]byte(nestedReordered))
	d, _ := DecodeMessageWrite([]byte(nestedSorted))
	fc, _ := c.Fingerprint()
	fd, _ := d.Fingerprint()
	if fc != fd {
		t.Fatalf("nested key order changed fingerprint")
	}

	precisionA := strings.Replace(validMessageWriteJSON, `"coins":125`, `"coins":9007199254740993`, 1)
	precisionB := strings.Replace(validMessageWriteJSON, `"coins":125`, `"coins":9007199254740992`, 1)
	pa, _ := DecodeMessageWrite([]byte(precisionA))
	pb, _ := DecodeMessageWrite([]byte(precisionB))
	fpa, err := pa.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	fpb, _ := pb.Fingerprint()
	if fpa == fpb {
		t.Fatalf("large integer precision lost in fingerprint")
	}
	floatA := strings.Replace(validMessageWriteJSON, `"coins":125`, `"coins":1.0`, 1)
	floatB := strings.Replace(validMessageWriteJSON, `"coins":125`, `"coins":1.00`, 1)
	fla, _ := DecodeMessageWrite([]byte(floatA))
	flb, _ := DecodeMessageWrite([]byte(floatB))
	ffla, _ := fla.Fingerprint()
	fflb, _ := flb.Fingerprint()
	if ffla == fflb {
		t.Fatalf("number literal precision not preserved")
	}

	changes := map[string]string{
		"version":      strings.Replace(validMessageWriteJSON, `"version":1`, `"version":1`, 1),
		"session":      strings.Replace(validMessageWriteJSON, `"sessionId":"s1"`, `"sessionId":"s2"`, 1),
		"turn":         strings.Replace(validMessageWriteJSON, `"turnId":42`, `"turnId":43`, 1),
		"candidate":    strings.Replace(validMessageWriteJSON, `"candidateId":"cB"`, `"candidateId":"cC"`, 1),
		"epoch":        strings.Replace(validMessageWriteJSON, `"selectionEpoch":5`, `"selectionEpoch":6`, 1),
		"operation":    strings.Replace(validMessageWriteJSON, `"operationId":"op7"`, `"operationId":"op8"`, 1),
		"baseRevision": strings.Replace(validMessageWriteJSON, `"baseRevision":7`, `"baseRevision":8`, 1),
		"action":       strings.Replace(validMessageWriteJSON, `"action":"message.replace"`, `"action":"message.initialize"`, 1),
		"value":        strings.Replace(validMessageWriteJSON, `"coins":125`, `"coins":126`, 1),
	}
	for name, raw := range changes {
		if name == "version" {
			continue
		}
		other, err := DecodeMessageWrite([]byte(raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		fo, err := other.Fingerprint()
		if err != nil {
			t.Fatal(err)
		}
		if fo == fa {
			t.Fatalf("%s change did not alter fingerprint", name)
		}
	}
}

func TestMessageWriteFingerprintValidatesStruct(t *testing.T) {
	m, err := DecodeMessageWrite([]byte(validMessageWriteJSON))
	if err != nil {
		t.Fatal(err)
	}
	bad := []MessageWrite{
		{},
		func() MessageWrite { x := m; x.Version = 2; return x }(),
		func() MessageWrite { x := m; x.SessionID = ""; return x }(),
		func() MessageWrite { x := m; x.Action = "message.patch"; return x }(),
		func() MessageWrite { x := m; x.Value = json.RawMessage(`[]`); return x }(),
		func() MessageWrite { x := m; x.Value = json.RawMessage(`{"a":1,"a":2}`); return x }(),
		func() MessageWrite { x := m; x.Value = json.RawMessage(`{"__proto__":1}`); return x }(),
		func() MessageWrite { x := m; x.Value = json.RawMessage(`not json`); return x }(),
	}
	for i, w := range bad {
		if _, err := w.Fingerprint(); !errors.Is(err, ErrMessageShape) {
			t.Fatalf("case %d: expected ErrMessageShape, got %v", i, err)
		}
	}
}

func binding() MessageBinding {
	return MessageBinding{SessionID: "s1", ActorID: "player", GrantID: "grant1", FrameEpoch: 3, GrantEpoch: 4, ExpiresAt: 2000}
}

func TestMessageBindingAllows(t *testing.T) {
	cur := binding()
	if !cur.Allows(cur, "s1", 1999) {
		t.Fatalf("matching binding should be allowed")
	}
	if cur.Allows(cur, "s1", 2000) {
		t.Fatalf("binding must expire at ExpiresAt")
	}
	if cur.Allows(cur, "s1", 2001) {
		t.Fatalf("binding must expire after ExpiresAt")
	}
	if cur.Allows(cur, "s2", 1000) {
		t.Fatalf("session mismatch must be denied")
	}
	if cur.Allows(cur, "", 1000) {
		t.Fatalf("empty session must be denied")
	}
	if cur.Allows(cur, "s1", 0) {
		t.Fatalf("invalid now must be denied")
	}

	mismatches := map[string]func(*MessageBinding){
		"session": func(b *MessageBinding) { b.SessionID = "s2" },
		"actor":   func(b *MessageBinding) { b.ActorID = "other" },
		"grant":   func(b *MessageBinding) { b.GrantID = "grant2" },
		"frame":   func(b *MessageBinding) { b.FrameEpoch = 2 },
		"epoch":   func(b *MessageBinding) { b.GrantEpoch = 5 },
		"expiry":  func(b *MessageBinding) { b.ExpiresAt = 1000 },
	}
	for name, mutate := range mismatches {
		p := binding()
		mutate(&p)
		if cur.Allows(p, "s1", 1000) {
			t.Fatalf("presented %s mismatch must be denied", name)
		}
	}

	invalidCurrent := map[string]func(*MessageBinding){
		"empty session": func(b *MessageBinding) { b.SessionID = "" },
		"empty actor":   func(b *MessageBinding) { b.ActorID = "" },
		"empty grant":   func(b *MessageBinding) { b.GrantID = "" },
		"zero frame":    func(b *MessageBinding) { b.FrameEpoch = 0 },
		"zero epoch":    func(b *MessageBinding) { b.GrantEpoch = 0 },
		"zero expiry":   func(b *MessageBinding) { b.ExpiresAt = 0 },
		"bad actor":     func(b *MessageBinding) { b.ActorID = "bad actor" },
	}
	for name, mutate := range invalidCurrent {
		c := binding()
		mutate(&c)
		if c.Allows(c, "s1", 1000) {
			t.Fatalf("invalid current %s must be denied", name)
		}
	}
	if cur.Allows(MessageBinding{}, "s1", 1000) {
		t.Fatalf("empty presented binding must be denied")
	}
	// Existing contract shape must stay JSON-friendly and comparable.
	if _, err := json.Marshal(cur); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal([]byte(cur.ActorID), []byte{}) {
		t.Fatal("actor lost")
	}
}
