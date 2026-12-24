package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrMessageShape is the stable rejection class for malformed v1 message
// writes and bindings. Callers report only the class, never raw payload text.
var ErrMessageShape = errors.New("invalid_shape")

const (
	messageValueLimit = 256 * 1024
	messageMaxDepth   = 32
	maxMessageIDLen   = 128
)

// MessageWrite is the strict v1 contract for one message-state write request.
// It carries validated input only; authorization and persistence live elsewhere.
type MessageWrite struct {
	Version        int             `json:"version"`
	SessionID      string          `json:"sessionId"`
	TurnID         int64           `json:"turnId"`
	CandidateID    string          `json:"candidateId"`
	SelectionEpoch int64           `json:"selectionEpoch"`
	OperationID    string          `json:"operationId"`
	BaseRevision   int64           `json:"baseRevision"`
	Action         string          `json:"action"`
	Value          json.RawMessage `json:"value"`
}

// MessageBinding is the host-derived frame capability for message.write.
type MessageBinding struct {
	SessionID  string `json:"sessionId"`
	ActorID    string `json:"actorId"`
	GrantID    string `json:"grantId"`
	FrameEpoch int64  `json:"frameEpoch"`
	GrantEpoch int64  `json:"grantEpoch"`
	ExpiresAt  int64  `json:"expiresAt"`
}

// DecodeMessageWrite strictly parses one v1 write request from raw JSON.
func DecodeMessageWrite(raw []byte) (MessageWrite, error) {
	if len(raw) == 0 || !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		return MessageWrite{}, shapeErr("bytes")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	root, err := dec.Token()
	if err != nil {
		return MessageWrite{}, shapeErr("json syntax")
	}
	if delim, ok := root.(json.Delim); !ok || delim != '{' {
		return MessageWrite{}, shapeErr("not object")
	}
	fields := make(map[string]any)
	var rawValue []byte
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return MessageWrite{}, shapeErr("json syntax")
		}
		key, ok := keyToken.(string)
		if !ok {
			return MessageWrite{}, shapeErr("object key")
		}
		if _, dup := fields[key]; dup {
			return MessageWrite{}, shapeErr("duplicate key")
		}
		switch key {
		case "value":
			keyEnd := dec.InputOffset()
			idx := keyEnd
			for idx < int64(len(raw)) && isJSONSpace(raw[idx]) {
				idx++
			}
			if idx >= int64(len(raw)) || raw[idx] != ':' {
				return MessageWrite{}, shapeErr("json syntax")
			}
			idx++
			for idx < int64(len(raw)) && isJSONSpace(raw[idx]) {
				idx++
			}
			valu, err := parseStrictJSONValue(dec, 1)
			if err != nil {
				return MessageWrite{}, err
			}
			obj, ok := valu.(map[string]any)
			if !ok {
				return MessageWrite{}, shapeErr("value not object")
			}
			end := dec.InputOffset()
			if idx < 0 || end < idx || end > int64(len(raw)) {
				return MessageWrite{}, shapeErr("value span")
			}
			rawValue = append([]byte(nil), raw[idx:end]...)
			fields[key] = obj
		default:
			tok, err := dec.Token()
			if err != nil {
				return MessageWrite{}, shapeErr("json syntax")
			}
			if _, isDelim := tok.(json.Delim); isDelim {
				return MessageWrite{}, shapeErr("field shape")
			}
			fields[key] = tok
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return MessageWrite{}, shapeErr("json syntax")
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return MessageWrite{}, shapeErr("object end")
	}
	if _, err := dec.Token(); err != io.EOF {
		return MessageWrite{}, shapeErr("trailing data")
	}
	if !hasExactKeys(fields, "version", "sessionId", "turnId", "candidateId", "selectionEpoch", "operationId", "baseRevision", "action", "value") {
		return MessageWrite{}, shapeErr("fields")
	}
	version, err := strictInt(fields["version"])
	if err != nil {
		return MessageWrite{}, shapeErr("version")
	}
	turnID, err := strictInt(fields["turnId"])
	if err != nil {
		return MessageWrite{}, shapeErr("turnId")
	}
	selectionEpoch, err := strictInt(fields["selectionEpoch"])
	if err != nil {
		return MessageWrite{}, shapeErr("selectionEpoch")
	}
	baseRevision, err := strictInt(fields["baseRevision"])
	if err != nil {
		return MessageWrite{}, shapeErr("baseRevision")
	}
	sessionID, okSession := fields["sessionId"].(string)
	candidateID, okCandidate := fields["candidateId"].(string)
	operationID, okOperation := fields["operationId"].(string)
	action, okAction := fields["action"].(string)
	if !okSession || !okCandidate || !okOperation || !okAction {
		return MessageWrite{}, shapeErr("string fields")
	}
	m := MessageWrite{
		Version:        int(version),
		SessionID:      sessionID,
		TurnID:         turnID,
		CandidateID:    candidateID,
		SelectionEpoch: selectionEpoch,
		OperationID:    operationID,
		BaseRevision:   baseRevision,
		Action:         action,
		Value:          json.RawMessage(rawValue),
	}
	if err := validateMessageWrite(m); err != nil {
		return MessageWrite{}, err
	}
	return m, nil
}

// Fingerprint returns the canonical SHA-256 request digest after applying the
// same validation as DecodeMessageWrite. Numbers keep their exact literal.
func (m MessageWrite) Fingerprint() (string, error) {
	valueTree, err := validateMessageWriteValue(m.Value)
	if err != nil {
		return "", err
	}
	if err := validateMessageWriteFields(m); err != nil {
		return "", err
	}
	canonical := map[string]any{
		"version":        json.Number(strconv.Itoa(m.Version)),
		"sessionId":      m.SessionID,
		"turnId":         json.Number(strconv.FormatInt(m.TurnID, 10)),
		"candidateId":    m.CandidateID,
		"selectionEpoch": json.Number(strconv.FormatInt(m.SelectionEpoch, 10)),
		"operationId":    m.OperationID,
		"baseRevision":   json.Number(strconv.FormatInt(m.BaseRevision, 10)),
		"action":         m.Action,
		"value":          valueTree,
	}
	var b strings.Builder
	if err := writeCanonicalJSON(&b, canonical); err != nil {
		return "", shapeErr("canonical")
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:]), nil
}

// Allows is a pure comparison of host-derived bindings. The current binding
// must be supplied by the trusted host; revocation bumps grant epoch.
func (current MessageBinding) Allows(presented MessageBinding, sessionID string, nowMs int64) bool {
	if nowMs <= 0 || current.ExpiresAt <= 0 || current.ExpiresAt <= nowMs {
		return false
	}
	if current.FrameEpoch <= 0 || current.GrantEpoch <= 0 {
		return false
	}
	if !validMessageID(sessionID) || !validMessageID(current.SessionID) ||
		!validMessageID(current.ActorID) || !validMessageID(current.GrantID) {
		return false
	}
	if current.SessionID != sessionID {
		return false
	}
	return presented == current
}

func shapeErr(where string) error {
	return fmt.Errorf("%w: %s", ErrMessageShape, where)
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func strictInt(v any) (int64, error) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, shapeErr("integer")
	}
	text := string(num)
	if strings.ContainsAny(text, ".eE+") {
		return 0, shapeErr("integer")
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, shapeErr("integer")
	}
	return n, nil
}

func parseStrictJSONValue(dec *json.Decoder, depth int) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, shapeErr("json syntax")
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	if depth > messageMaxDepth {
		return nil, shapeErr("nesting")
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return nil, shapeErr("json syntax")
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, shapeErr("object key")
			}
			if _, dup := obj[key]; dup {
				return nil, shapeErr("duplicate key")
			}
			if isPrototypeKey(key) {
				return nil, shapeErr("prototype key")
			}
			value, err := parseStrictJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj[key] = value
		}
		end, err := dec.Token()
		if err != nil {
			return nil, shapeErr("json syntax")
		}
		if endDelim, ok := end.(json.Delim); !ok || endDelim != '}' {
			return nil, shapeErr("object end")
		}
		return obj, nil
	case '[':
		arr := make([]any, 0)
		for dec.More() {
			value, err := parseStrictJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, value)
		}
		end, err := dec.Token()
		if err != nil {
			return nil, shapeErr("json syntax")
		}
		if endDelim, ok := end.(json.Delim); !ok || endDelim != ']' {
			return nil, shapeErr("array end")
		}
		return arr, nil
	default:
		return nil, shapeErr("delimiter")
	}
}

func isPrototypeKey(key string) bool {
	switch strings.ToLower(key) {
	case "__proto__", "prototype", "constructor":
		return true
	}
	return false
}

func validMessageID(id string) bool {
	if id == "" || len(id) > maxMessageIDLen || !utf8.ValidString(id) {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !alnum && c != '_' {
				return false
			}
			continue
		}
		if !alnum && c != '_' && c != '-' && c != '.' && c != ':' {
			return false
		}
	}
	return true
}

func validateMessageWrite(m MessageWrite) error {
	if _, err := validateMessageWriteValue(m.Value); err != nil {
		return err
	}
	return validateMessageWriteFields(m)
}

func validateMessageWriteFields(m MessageWrite) error {
	if m.Version != 1 {
		return shapeErr("version")
	}
	if !validMessageID(m.SessionID) {
		return shapeErr("sessionId")
	}
	if m.TurnID <= 0 {
		return shapeErr("turnId")
	}
	if !validMessageID(m.CandidateID) {
		return shapeErr("candidateId")
	}
	if m.SelectionEpoch <= 0 {
		return shapeErr("selectionEpoch")
	}
	if !validMessageID(m.OperationID) {
		return shapeErr("operationId")
	}
	if m.BaseRevision < 0 {
		return shapeErr("baseRevision")
	}
	if m.Action != "message.initialize" && m.Action != "message.replace" {
		return shapeErr("action")
	}
	return nil
}

func validateMessageWriteValue(raw []byte) (any, error) {
	if len(raw) == 0 || len(raw) > messageValueLimit || !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		return nil, shapeErr("value bytes")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	value, err := parseStrictJSONValue(dec, 1)
	if err != nil {
		return nil, err
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, shapeErr("value not object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, shapeErr("value trailing")
	}
	return obj, nil
}

func writeCanonicalJSON(b *strings.Builder, value any) error {
	switch v := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			encodedKey, err := json.Marshal(key)
			if err != nil {
				return err
			}
			b.Write(encodedKey)
			b.WriteByte(':')
			if err := writeCanonicalJSON(b, v[key]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		return nil
	case []any:
		b.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonicalJSON(b, item); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	case string:
		encoded, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b.Write(encoded)
		return nil
	case json.Number:
		b.WriteString(string(v))
		return nil
	case bool:
		b.WriteString(strconv.FormatBool(v))
		return nil
	case nil:
		b.WriteString("null")
		return nil
	default:
		return shapeErr("canonical type")
	}
}
