package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// zeroReader streams size bytes of '0' without allocating them all at once,
// mirroring the uploadZeroReader pattern in file_upload_limits_test.go so an
// over-limit body test doesn't itself allocate megabytes per assertion.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '0'
	}
	return len(p), nil
}

// oversizedJSONStringBody returns a single JSON object with one string field
// whose value is totalBytes long overall. json.Decoder stops once it has a
// complete top-level value, so a small object followed by padding never trips
// the reader (see agent_body_limit.go's decodeAgentSubtreeJSONBody doc) — the
// oversized value has to be inside the one JSON value itself.
func oversizedJSONStringBody(totalBytes int) io.Reader {
	prefix := []byte(`{"name":"`)
	suffix := []byte(`"}`)
	valueLen := totalBytes - len(prefix) - len(suffix)
	return io.MultiReader(bytes.NewReader(prefix), io.LimitReader(zeroReader{}, int64(valueLen)), bytes.NewReader(suffix))
}

func TestDecodeAgentJSONBody_OverLimitRejected(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/agents", oversizedJSONStringBody(maxAgentRequestBodyBytes+1))
	w := httptest.NewRecorder()

	var dst CreateAgentRequest
	_, ok := decodeAgentJSONBody(w, req, &dst)
	if ok {
		t.Fatal("expected decodeAgentJSONBody to reject an over-limit body")
	}
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), strconv.Itoa(maxAgentRequestBodyBytes)) {
		t.Errorf("error body should name the byte limit %d; got %s", maxAgentRequestBodyBytes, w.Body.String())
	}
}

func TestDecodeAgentJSONBody_WellFormedAccepted(t *testing.T) {
	body := bytes.NewReader([]byte(`{"name":"ok"}`))
	req := httptest.NewRequest(http.MethodPost, "/api/agents", body)
	w := httptest.NewRecorder()

	var dst CreateAgentRequest
	rawFields, ok := decodeAgentJSONBody(w, req, &dst)
	if !ok {
		t.Fatalf("expected decodeAgentJSONBody to accept a well-formed body, got %d: %s", w.Code, w.Body.String())
	}
	if dst.Name != "ok" {
		t.Errorf("dst not populated: got name %q", dst.Name)
	}
	if _, present := rawFields["name"]; !present {
		t.Errorf("rawFields should contain name")
	}
}

func TestDecodeAgentJSONBody_MalformedRejected(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/agents", bytes.NewReader([]byte(`{not json`)))
	w := httptest.NewRecorder()

	var dst CreateAgentRequest
	_, ok := decodeAgentJSONBody(w, req, &dst)
	if ok {
		t.Fatal("expected decodeAgentJSONBody to reject malformed JSON")
	}
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid request body") {
		t.Errorf("expected the generic invalid-body message, got %s", w.Body.String())
	}
}

func TestDecodeAgentSubtreeJSONBody_OverLimitRejected(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/agents/mika", oversizedJSONStringBody(maxAgentRequestBodyBytes+1))
	w := httptest.NewRecorder()

	var dst struct {
		Name string `json:"name"`
	}
	ok := decodeAgentSubtreeJSONBody(w, req, &dst)
	if ok {
		t.Fatal("expected decodeAgentSubtreeJSONBody to reject an over-limit body")
	}
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), strconv.Itoa(maxAgentRequestBodyBytes)) {
		t.Errorf("error body should name the byte limit %d; got %s", maxAgentRequestBodyBytes, w.Body.String())
	}
}

func TestDecodeAgentSubtreeJSONBody_WellFormedAccepted(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/agents/mika", bytes.NewReader([]byte(`{"name":"ok"}`)))
	w := httptest.NewRecorder()

	var dst struct {
		Name string `json:"name"`
	}
	ok := decodeAgentSubtreeJSONBody(w, req, &dst)
	if !ok {
		t.Fatalf("expected decodeAgentSubtreeJSONBody to accept a well-formed body, got %d: %s", w.Code, w.Body.String())
	}
	if dst.Name != "ok" {
		t.Errorf("dst not populated: got name %q", dst.Name)
	}
}

func TestDecodeAgentSubtreeJSONBody_MalformedRejected(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/agents/mika", bytes.NewReader([]byte(`{not json`)))
	w := httptest.NewRecorder()

	var dst struct {
		Name string `json:"name"`
	}
	ok := decodeAgentSubtreeJSONBody(w, req, &dst)
	if ok {
		t.Fatal("expected decodeAgentSubtreeJSONBody to reject malformed JSON")
	}
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid request body") {
		t.Errorf("expected the generic invalid-body message, got %s", w.Body.String())
	}
}

// TestUpdateAgent_InstructionsOverLimitRejected asserts the field-level cap
// (§2c): a body comfortably under maxAgentRequestBodyBytes but whose
// instructions value alone exceeds maxAgentInstructionsBytes is rejected 400
// naming "instructions", not 413 (the body-size cap never trips) and not a
// silent truncation.
func TestUpdateAgent_InstructionsOverLimitRejected(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}

	agentID := createHandlerTestAgent(t, "instructions-over-limit-agent", nil)

	body := map[string]any{
		"instructions": strings.Repeat("x", maxAgentInstructionsBytes+1),
	}
	req := newRequest(http.MethodPut, "/api/agents/"+agentID, body)
	req = withURLParam(req, "id", agentID)
	w := httptest.NewRecorder()
	testHandler.UpdateAgent(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "instructions") || !strings.Contains(w.Body.String(), strconv.Itoa(maxAgentInstructionsBytes)) {
		t.Errorf("error body should name instructions and the byte limit %d; got %s", maxAgentInstructionsBytes, w.Body.String())
	}
}

// TestUpdateAgent_InstructionsUnderLimitStoredByteIdentical guards against
// truncation: a value comfortably under the ceiling must round-trip exactly,
// not merely succeed with a 200.
func TestUpdateAgent_InstructionsUnderLimitStoredByteIdentical(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()

	agentID := createHandlerTestAgent(t, "instructions-under-limit-agent", nil)
	want := strings.Repeat("y", maxAgentInstructionsBytes-1024)

	body := map[string]any{"instructions": want}
	req := newRequest(http.MethodPut, "/api/agents/"+agentID, body)
	req = withURLParam(req, "id", agentID)
	w := httptest.NewRecorder()
	testHandler.UpdateAgent(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var stored string
	if err := testPool.QueryRow(ctx, `SELECT instructions FROM agent WHERE id = $1`, agentID).Scan(&stored); err != nil {
		t.Fatalf("failed to read back instructions: %v", err)
	}
	if len(stored) != len(want) || stored != want {
		t.Errorf("instructions not stored byte-identical: got len %d, want len %d", len(stored), len(want))
	}
}

// TestAttachLabelToAgent_FieldMissingMessagePreserved catches the likely
// mistake in splitting shape B's combined decode-and-validate condition:
// dropping the field-missing guard while separating it from the decode error.
func TestAttachLabelToAgent_FieldMissingMessagePreserved(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}

	agentID := createHandlerTestAgent(t, "label-missing-field-agent", nil)

	req := newRequest(http.MethodPost, "/api/agents/"+agentID+"/labels", map[string]any{})
	req = withURLParam(req, "id", agentID)
	w := httptest.NewRecorder()
	testHandler.AttachLabelToAgent(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "label_id is required") {
		t.Errorf("expected the original field-missing message verbatim, got %s", w.Body.String())
	}
}

func TestSetAgentSkillEnabled_FieldMissingMessagePreserved(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}

	agentID := createHandlerTestAgent(t, "skill-enabled-missing-field-agent", nil)

	req := newRequest(http.MethodPut, "/api/agents/"+agentID+"/skills/00000000-0000-0000-0000-000000000000/enabled", map[string]any{})
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", agentID)
	rctx.URLParams.Add("skillId", "00000000-0000-0000-0000-000000000000")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	testHandler.SetAgentSkillEnabled(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "enabled is required") {
		t.Errorf("expected the original field-missing message verbatim, got %s", w.Body.String())
	}
}

func TestSetAgentRuntimeSkillEnabled_FieldMissingMessagePreserved(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}

	agentID := createHandlerTestAgent(t, "runtime-skill-enabled-missing-field-agent", nil)

	req := newRequest(http.MethodPut, "/api/agents/"+agentID+"/runtime-skills/enabled", map[string]any{})
	req = withURLParam(req, "id", agentID)
	w := httptest.NewRecorder()
	testHandler.SetAgentRuntimeSkillEnabled(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "runtime_id, root, key, and enabled are required") {
		t.Errorf("expected the original field-missing message verbatim, got %s", w.Body.String())
	}
}

// TestUpdateAgentEnv_OverLimitBodyRejected is the one end-to-end 413 through
// the router per the plan: a single oversized custom_env value must be
// rejected 413 and must leave the agent's stored custom_env unchanged.
func TestUpdateAgentEnv_OverLimitBodyRejected(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()

	agentID := createHandlerTestAgent(t, "env-over-limit-agent", nil)
	if _, err := testPool.Exec(ctx, `UPDATE agent SET custom_env = '{"PRE":"existing"}' WHERE id = $1`, agentID); err != nil {
		t.Fatalf("failed to seed custom_env: %v", err)
	}

	prefix := []byte(`{"custom_env":{"BIG":"`)
	suffix := []byte(`"}}`)
	valueLen := maxAgentRequestBodyBytes + 1 - len(prefix) - len(suffix)
	body := io.MultiReader(bytes.NewReader(prefix), io.LimitReader(zeroReader{}, int64(valueLen)), bytes.NewReader(suffix))

	req := httptest.NewRequest(http.MethodPut, "/api/agents/"+agentID+"/env", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-ID", testUserID)
	req.Header.Set("X-Workspace-ID", testWorkspaceID)
	req = withURLParam(req, "id", agentID)
	w := httptest.NewRecorder()
	testHandler.UpdateAgentEnv(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d: %s", w.Code, w.Body.String())
	}

	var stored string
	if err := testPool.QueryRow(ctx, `SELECT custom_env::text FROM agent WHERE id = $1`, agentID).Scan(&stored); err != nil {
		t.Fatalf("failed to read back custom_env: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(stored), &got); err != nil {
		t.Fatalf("failed to decode stored custom_env: %v", err)
	}
	want := map[string]string{"PRE": "existing"}
	if got["PRE"] != want["PRE"] || len(got) != len(want) {
		t.Errorf("custom_env must be unchanged after a rejected over-limit write: got %v, want %v", got, want)
	}
}
