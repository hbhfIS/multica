package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

const (
	// maxAgentRequestBodyBytes caps a create/update agent request body at 1 MiB.
	// The agents routes previously had no application-level ceiling at all, so the
	// only limit was whatever client_max_body_size the reverse proxy in front of
	// the instance happened to carry (nginx defaults to 1m). Matches
	// maxCloudRuntimeRequestBodySize in cloud_runtime.go.
	//
	// 1 MiB is deliberately far above real usage: the largest rendered agent
	// instructions in production are ~112 KB, and hbhfIS/agents' deploy tooling
	// submits bodies up to 130 000 bytes. Nothing near 128 KB is safe here.
	maxAgentRequestBodyBytes = 1 << 20

	// maxAgentInstructionsBytes caps the instructions field itself, measured in
	// bytes rather than runes because the ceiling exists to bound storage and the
	// per-task prompt render, not display width.
	maxAgentInstructionsBytes = 512 << 10
)

// writeAgentBodyError maps a failed body read on an /api/agents route to 413
// when the body exceeded maxAgentRequestBodyBytes, and to the pre-existing
// generic 400 otherwise. Keeping the two wrappers on one mapping is what makes
// "every agents route answers an over-limit body the same way" checkable.
func writeAgentBodyError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("request body must be %d bytes or fewer", maxAgentRequestBodyBytes))
		return
	}
	writeError(w, http.StatusBadRequest, "invalid request body")
}

// decodeAgentJSONBody bounds the request body before reading it and maps an
// over-limit read to 413 naming the ceiling, rather than to the generic 400
// "invalid request body" (which reads as a client bug) or to an unbounded
// allocation. Mirrors readCloudRuntimeJSONBody in cloud_runtime.go.
func decodeAgentJSONBody(w http.ResponseWriter, r *http.Request, dst any) (map[string]json.RawMessage, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentRequestBodyBytes)
	rawFields, err := decodeJSONBodyWithRawFields(r.Body, dst)
	if err != nil {
		writeAgentBodyError(w, err)
		return nil, false
	}
	return rawFields, true
}

// decodeAgentSubtreeJSONBody bounds the body of any /api/agents request and
// decodes it, so no handler in that route block can be made to allocate
// without limit. Same ceiling and same error mapping as decodeAgentJSONBody;
// the split exists only because these callers need no raw-field map.
func decodeAgentSubtreeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentRequestBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeAgentBodyError(w, err)
		return false
	}
	return true
}
