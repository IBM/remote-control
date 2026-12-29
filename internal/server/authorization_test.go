package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/IBM/remote-control/internal/common/config"
	"github.com/IBM/remote-control/internal/common/types"
)

// withAuthContext injects an AuthContext into the request, mimicking what
// authMiddleware does in production.
func withAuthContext(r *http.Request, clientID string, mode types.AuthMode) *http.Request {
	authCtx := &types.AuthContext{
		Mode:     mode,
		ClientID: clientID,
		Verified: true,
		Source:   "test",
	}
	return r.WithContext(context.WithValue(r.Context(), types.AuthContextKey, authCtx))
}

// serveWithAuth executes a handler request directly (no TCP round-trip) so the
// injected AuthContext survives to the handler.
func serveWithAuth(t *testing.T, srv *Server, method, target string, body any, clientID string, mode types.AuthMode) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req = withAuthContext(req, clientID, mode)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)
	return w
}

func newAuthTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := &config.Config{
		RequireApproval: true,
		MaxOutputBuffer: 1024 * 1024,
	}
	return NewServer(":0", cfg)
}

func createSessionAuth(t *testing.T, srv *Server, callerID string, mode types.AuthMode) types.SessionInfo {
	t.Helper()
	w := serveWithAuth(t, srv, http.MethodPost, "/sessions",
		types.CreateSessionRequest{Name: "test"}, callerID, mode)
	if w.Code != http.StatusCreated {
		t.Fatalf("create session: expected 201, got %d", w.Code)
	}
	var sess types.SessionInfo
	if err := json.NewDecoder(w.Body).Decode(&sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	return sess
}

func registerClientAuth(t *testing.T, srv *Server, sessionID, callerID string, mode types.AuthMode) types.RegisterClientResponse {
	t.Helper()
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sessionID+"/clients", nil, callerID, mode)
	if w.Code != http.StatusOK {
		t.Fatalf("register client: expected 200, got %d", w.Code)
	}
	var reg types.RegisterClientResponse
	if err := json.NewDecoder(w.Body).Decode(&reg); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	return reg
}

/* --- Sub-Task 1: Host impersonation via HTTP registration ---------------- */

func TestRegisterAsHostBlockedForNonHostIdentity(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	// Attacker with a valid but non-host identity tries to register as host.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients?client_id=host", nil, "attacker", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host claiming host slot, got %d", w.Code)
	}
}

func TestRegisterAsHostAllowedForHostIdentity(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	// Caller whose identity IS "host" should be allowed to register as host.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients?client_id=host", nil, types.HostClientID, types.AuthModeMTLS)
	if w.Code != http.StatusOK {
		t.Errorf("expected 200 for host claiming host slot, got %d", w.Code)
	}
}

func TestRegisterAsNonHostAllowedForAnyIdentity(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	// Any authenticated caller can register as a regular (non-host) client.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients", nil, "some-client", types.AuthModeMTLS)
	if w.Code != http.StatusOK {
		t.Errorf("expected 200 for non-host client registration, got %d", w.Code)
	}
}

func TestRegisterAsHostAllowedInNoneMode(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, "anonymous", types.AuthModeNone)

	// In AuthModeNone, host-slot registration is not restricted.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients?client_id=host", nil, "anonymous", types.AuthModeNone)
	if w.Code != http.StatusOK {
		t.Errorf("expected 200 in none-mode, got %d", w.Code)
	}
}

/* --- Sub-Task 2: Approve/deny restricted to host identity --------------- */

func TestApproveClientByNonHostForbidden(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
	reg := registerClientAuth(t, srv, sess.ID, "client-a", types.AuthModeMTLS)

	// A non-host tries to approve the pending client.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients/"+reg.ClientID+"/approve",
		types.ApproveClientRequest{Permission: types.PermissionReadWrite},
		"client-a", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host approving client, got %d", w.Code)
	}
}

func TestApproveClientByHostAllowed(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
	reg := registerClientAuth(t, srv, sess.ID, "client-b", types.AuthModeMTLS)

	// The host approves the pending client.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients/"+reg.ClientID+"/approve",
		types.ApproveClientRequest{Permission: types.PermissionReadWrite},
		types.HostClientID, types.AuthModeMTLS)
	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204 for host approving client, got %d", w.Code)
	}
}

func TestDenyClientByNonHostForbidden(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
	reg := registerClientAuth(t, srv, sess.ID, "client-c", types.AuthModeMTLS)

	// A non-host tries to deny the pending client.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients/"+reg.ClientID+"/deny",
		nil, "client-c", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host denying client, got %d", w.Code)
	}
}

func TestDenyClientByHostAllowed(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
	reg := registerClientAuth(t, srv, sess.ID, "client-d", types.AuthModeMTLS)

	// The host denies the pending client.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients/"+reg.ClientID+"/deny",
		nil, types.HostClientID, types.AuthModeMTLS)
	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204 for host denying client, got %d", w.Code)
	}
}

func TestApproveClientAllowedInNoneMode(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, "anonymous", types.AuthModeNone)
	reg := registerClientAuth(t, srv, sess.ID, "anonymous", types.AuthModeNone)

	// In AuthModeNone, any caller may approve.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients/"+reg.ClientID+"/approve",
		types.ApproveClientRequest{Permission: types.PermissionReadWrite},
		"anonymous", types.AuthModeNone)
	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204 in none-mode, got %d", w.Code)
	}
}

/* --- Client identity bound to authenticated principal ------------------- */

// approveAuth has the host approve the given client with the given permission.
func approveAuth(t *testing.T, srv *Server, sessionID, clientID string, perm types.Permission) {
	t.Helper()
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sessionID+"/clients/"+clientID+"/approve",
		types.ApproveClientRequest{Permission: perm},
		types.HostClientID, types.AuthModeMTLS)
	if w.Code != http.StatusNoContent {
		t.Fatalf("approve client: expected 204, got %d", w.Code)
	}
}

func stdinBody() types.StdinEntry {
	return types.StdinEntry{Data: []byte("id\n")}
}

func TestStdinAsHostBlockedForNonHostIdentity(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	// Attacker with a valid but unapproved identity claims to be the host.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/stdin?client_id=host", stdinBody(), "attacker", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host submitting stdin as host, got %d", w.Code)
	}

	// Nothing may have reached the host's stdin queue.
	s, err := srv.store.Get(sess.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if queued := s.PeekClientQueue(types.HostClientID, types.WSMessageStdin); len(queued) != 0 {
		t.Errorf("expected empty host stdin queue, got %d entries", len(queued))
	}
}

func TestStdinAsHostAllowedForHostIdentity(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/stdin?client_id=host", stdinBody(), types.HostClientID, types.AuthModeMTLS)
	if w.Code != http.StatusCreated {
		t.Errorf("expected 201 for host submitting stdin, got %d", w.Code)
	}
}

func TestStdinWithAnotherIdentitysClientForbidden(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
	reg := registerClientAuth(t, srv, sess.ID, "alice", types.AuthModeMTLS)
	approveAuth(t, srv, sess.ID, reg.ClientID, types.PermissionReadWrite)

	// Mallory knows alice's client ID and tries to use it.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/stdin?client_id="+reg.ClientID, stdinBody(), "mallory", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for stdin with another identity's client, got %d", w.Code)
	}

	// Alice can use her own client.
	w = serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/stdin?client_id="+reg.ClientID, stdinBody(), "alice", types.AuthModeMTLS)
	if w.Code != http.StatusCreated {
		t.Errorf("expected 201 for stdin from owning identity, got %d", w.Code)
	}
}

func TestStdinAsHostAllowedInNoneMode(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, "anonymous", types.AuthModeNone)

	// In AuthModeNone, the host identity is not restricted.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/stdin?client_id=host", stdinBody(), "anonymous", types.AuthModeNone)
	if w.Code != http.StatusCreated {
		t.Errorf("expected 201 in none-mode, got %d", w.Code)
	}
}

func TestPollAckAsHostBlockedForNonHostIdentity(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	for _, op := range []string{"poll", "ack"} {
		target := fmt.Sprintf("/sessions/%s/%d/%s?client_id=host", sess.ID, types.WSMessageStdin, op)
		if w := serveWithAuth(t, srv, http.MethodGet, target, nil, "attacker", types.AuthModeMTLS); w.Code != http.StatusForbidden {
			t.Errorf("%s: expected 403 for non-host acting as host, got %d", op, w.Code)
		}
		if w := serveWithAuth(t, srv, http.MethodGet, target, nil, types.HostClientID, types.AuthModeMTLS); w.Code != http.StatusOK {
			t.Errorf("%s: expected 200 for host, got %d", op, w.Code)
		}
	}
}

func TestPollAckWithAnotherIdentitysClientForbidden(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
	reg := registerClientAuth(t, srv, sess.ID, "alice", types.AuthModeMTLS)
	approveAuth(t, srv, sess.ID, reg.ClientID, types.PermissionReadOnly)

	for _, op := range []string{"poll", "ack"} {
		target := fmt.Sprintf("/sessions/%s/%d/%s?client_id=%s", sess.ID, types.WSMessageOutput, op, reg.ClientID)
		if w := serveWithAuth(t, srv, http.MethodGet, target, nil, "mallory", types.AuthModeMTLS); w.Code != http.StatusForbidden {
			t.Errorf("%s: expected 403 for another identity's client, got %d", op, w.Code)
		}
		if w := serveWithAuth(t, srv, http.MethodGet, target, nil, "alice", types.AuthModeMTLS); w.Code != http.StatusOK {
			t.Errorf("%s: expected 200 for owning identity, got %d", op, w.Code)
		}
	}
}

func TestPollRequiresApproval(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
	reg := registerClientAuth(t, srv, sess.ID, "alice", types.AuthModeMTLS)
	target := fmt.Sprintf("/sessions/%s/%d/poll?client_id=%s", sess.ID, types.WSMessageOutput, reg.ClientID)

	if w := serveWithAuth(t, srv, http.MethodGet, target, nil, "alice", types.AuthModeMTLS); w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for pending client poll, got %d", w.Code)
	}
	approveAuth(t, srv, sess.ID, reg.ClientID, types.PermissionReadOnly)
	if w := serveWithAuth(t, srv, http.MethodGet, target, nil, "alice", types.AuthModeMTLS); w.Code != http.StatusOK {
		t.Errorf("expected 200 for approved client poll, got %d", w.Code)
	}
}

/* --- Host-only session and output routes ------------------------------- */

func TestCreateSessionByNonHostForbidden(t *testing.T) {
	srv := newAuthTestServer(t)

	w := serveWithAuth(t, srv, http.MethodPost, "/sessions",
		types.CreateSessionRequest{Name: "attacker"}, "attacker", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host creating a session, got %d", w.Code)
	}

	// The host identity may create sessions.
	createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
}

func TestCreateSessionWithExistingIDConflict(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	// A non-host is stopped at the host check before the duplicate check.
	w := serveWithAuth(t, srv, http.MethodPost, "/sessions",
		types.CreateSessionRequest{ID: sess.ID, Name: "hijacked"}, "attacker", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host recreating an existing session, got %d", w.Code)
	}

	// Even the host may not overwrite a live session.
	w = serveWithAuth(t, srv, http.MethodPost, "/sessions",
		types.CreateSessionRequest{ID: sess.ID, Name: "hijacked"}, types.HostClientID, types.AuthModeMTLS)
	if w.Code != http.StatusConflict {
		t.Errorf("expected 409 for recreating an existing session, got %d", w.Code)
	}

	stored, err := srv.store.Get(sess.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if stored.Info.Name != "test" {
		t.Errorf("expected original session preserved, got name %q", stored.Info.Name)
	}
}

func TestListSessionsByNonHostForbidden(t *testing.T) {
	srv := newAuthTestServer(t)
	createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	w := serveWithAuth(t, srv, http.MethodGet, "/sessions", nil, "stranger", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host listing sessions, got %d", w.Code)
	}

	if w := serveWithAuth(t, srv, http.MethodGet, "/sessions", nil, types.HostClientID, types.AuthModeMTLS); w.Code != http.StatusOK {
		t.Errorf("expected 200 for host listing sessions, got %d", w.Code)
	}
}

func TestDeleteSessionByNonHostForbidden(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	w := serveWithAuth(t, srv, http.MethodDelete, "/sessions/"+sess.ID, nil, "attacker", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host deleting a session, got %d", w.Code)
	}
	if _, err := srv.store.Get(sess.ID); err != nil {
		t.Errorf("session must survive a forbidden delete: %v", err)
	}

	if w := serveWithAuth(t, srv, http.MethodDelete, "/sessions/"+sess.ID, nil, types.HostClientID, types.AuthModeMTLS); w.Code != http.StatusNoContent {
		t.Errorf("expected 204 for host deleting a session, got %d", w.Code)
	}
}

func TestPatchSessionByNonHostForbidden(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)

	w := serveWithAuth(t, srv, http.MethodPatch, "/sessions/"+sess.ID,
		types.PatchSessionRequest{ExitCode: 0}, "stranger", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host completing a session, got %d", w.Code)
	}
	if stored, err := srv.store.Get(sess.ID); err != nil || stored.Info.Status != types.SessionStatusActive {
		t.Errorf("session must stay active after a forbidden patch: status=%v err=%v", stored, err)
	}

	w = serveWithAuth(t, srv, http.MethodPatch, "/sessions/"+sess.ID,
		types.PatchSessionRequest{ExitCode: 0}, types.HostClientID, types.AuthModeMTLS)
	if w.Code != http.StatusOK {
		t.Errorf("expected 200 for host completing a session, got %d", w.Code)
	}
}

func TestAppendOutputByNonHostForbidden(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
	reg := registerClientAuth(t, srv, sess.ID, "viewer", types.AuthModeMTLS)
	approveAuth(t, srv, sess.ID, reg.ClientID, types.PermissionReadOnly)

	chunk := types.OutputChunk{Stream: types.StreamStdout, Data: []byte("FAKE-OUTPUT-FROM-REJECTED")}
	w := serveWithAuth(t, srv, http.MethodPost, "/sessions/"+sess.ID+"/output", chunk, "rejected", types.AuthModeMTLS)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for non-host appending output, got %d", w.Code)
	}

	// The forged chunk must not reach (or be buffered for) approved viewers.
	poll := serveWithAuth(t, srv, http.MethodGet,
		fmt.Sprintf("/sessions/%s/%d/poll?client_id=%s", sess.ID, types.WSMessageOutput, reg.ClientID), nil, "viewer", types.AuthModeMTLS)
	if poll.Code != http.StatusOK {
		t.Fatalf("viewer poll: expected 200, got %d", poll.Code)
	}
	var pollResp types.PollResponse
	if err := json.NewDecoder(poll.Body).Decode(&pollResp); err != nil {
		t.Fatalf("decode poll: %v", err)
	}
	if len(pollResp.Elements) != 0 {
		t.Errorf("expected no output from non-host append, got %d elements", len(pollResp.Elements))
	}

	// The host's own output still flows.
	w = serveWithAuth(t, srv, http.MethodPost, "/sessions/"+sess.ID+"/output",
		types.OutputChunk{Stream: types.StreamStdout, Data: []byte("real output")}, types.HostClientID, types.AuthModeMTLS)
	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204 for host appending output, got %d", w.Code)
	}
}

func TestSessionRoutesAllowedInNoneMode(t *testing.T) {
	srv := newAuthTestServer(t)

	w := serveWithAuth(t, srv, http.MethodPost, "/sessions",
		types.CreateSessionRequest{Name: "none"}, "anonymous", types.AuthModeNone)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 in none-mode, got %d", w.Code)
	}
	var sess types.SessionInfo
	if err := json.NewDecoder(w.Body).Decode(&sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}

	if w := serveWithAuth(t, srv, http.MethodGet, "/sessions", nil, "anonymous", types.AuthModeNone); w.Code != http.StatusOK {
		t.Errorf("expected 200 listing in none-mode, got %d", w.Code)
	}
	if w := serveWithAuth(t, srv, http.MethodPost, "/sessions/"+sess.ID+"/output",
		types.OutputChunk{Stream: types.StreamStdout, Data: []byte("hi")}, "anonymous", types.AuthModeNone); w.Code != http.StatusNoContent {
		t.Errorf("expected 204 appending output in none-mode, got %d", w.Code)
	}
	if w := serveWithAuth(t, srv, http.MethodPatch, "/sessions/"+sess.ID,
		types.PatchSessionRequest{ExitCode: 0}, "anonymous", types.AuthModeNone); w.Code != http.StatusOK {
		t.Errorf("expected 200 completing in none-mode, got %d", w.Code)
	}
}

func TestWebSocketOutputOnlyFromHostRecord(t *testing.T) {
	cfg := &config.Config{RequireApproval: false, MaxOutputBuffer: 1024 * 1024}
	server := NewServer(":0", cfg)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	sessionID := "test-ws-output-host-only"
	if _, err := server.store.Create(&sessionID, nil, cfg, ""); err != nil {
		t.Fatalf("create session: %v", err)
	}

	attackerConn, _, err := newTestWSClient(t, ts, sessionID, "attacker-client")
	if err != nil {
		t.Fatalf("attacker dial: %v", err)
	}
	defer attackerConn.Close()
	hostConn, _, err := newTestWSClient(t, ts, sessionID, types.HostClientID)
	if err != nil {
		t.Fatalf("host dial: %v", err)
	}
	defer hostConn.Close()
	time.Sleep(100 * time.Millisecond)

	// Observe delivery through an approved viewer's poll queue: output
	// appended by anyone other than the host must never appear there.
	viewer := registerClientAuth(t, server, sessionID, "anonymous", types.AuthModeNone)
	viewerPoll := func() int {
		w := serveWithAuth(t, server, http.MethodGet,
			fmt.Sprintf("/sessions/%s/%d/poll?client_id=%s", sessionID, types.WSMessageOutput, viewer.ClientID), nil, "anonymous", types.AuthModeNone)
		if w.Code != http.StatusOK {
			t.Fatalf("viewer poll: expected 200, got %d", w.Code)
		}
		var pollResp types.PollResponse
		if err := json.NewDecoder(w.Body).Decode(&pollResp); err != nil {
			t.Fatalf("decode poll: %v", err)
		}
		return len(pollResp.Elements)
	}

	if err := attackerConn.WriteJSON(types.WSMessage{Type: types.WSMessageOutput,
		Message: mustMarshalJSON(t, types.OutputChunk{Stream: types.StreamStdout, Data: []byte("FAKE-WS-OUTPUT")})}); err != nil {
		t.Fatalf("attacker write: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if n := viewerPoll(); n != 0 {
		t.Errorf("expected non-host WebSocket output to be rejected, viewer got %d chunks", n)
	}

	if err := hostConn.WriteJSON(types.WSMessage{Type: types.WSMessageOutput,
		Message: mustMarshalJSON(t, types.OutputChunk{Stream: types.StreamStdout, Data: []byte("real output")})}); err != nil {
		t.Fatalf("host write: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && viewerPoll() == 0 {
		time.Sleep(25 * time.Millisecond)
	}
	if n := viewerPoll(); n != 1 {
		t.Errorf("expected host WebSocket output to reach viewer, got %d chunks", n)
	}
}

func TestRegisterReuseBlockedForAnotherIdentity(t *testing.T) {
	srv := newAuthTestServer(t)
	sess := createSessionAuth(t, srv, types.HostClientID, types.AuthModeMTLS)
	alice := registerClientAuth(t, srv, sess.ID, "alice", types.AuthModeMTLS)
	approveAuth(t, srv, sess.ID, alice.ClientID, types.PermissionReadWrite)

	// Mallory tries to take over alice's record by supplying its ID.
	w := serveWithAuth(t, srv, http.MethodPost,
		"/sessions/"+sess.ID+"/clients?client_id="+alice.ClientID, nil, "mallory", types.AuthModeMTLS)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var reg types.RegisterClientResponse
	if err := json.NewDecoder(w.Body).Decode(&reg); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	if reg.ClientID == alice.ClientID {
		t.Error("expected a fresh client ID, got alice's")
	}
	if reg.Status != types.ApprovalPending {
		t.Errorf("expected new record to be pending, got %s", reg.Status)
	}

	// Alice's record is untouched.
	s, err := srv.store.Get(sess.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if c := s.GetClient(alice.ClientID); c == nil || c.Owner() != "alice" || c.Info.Approval != types.ApprovalApproved {
		t.Error("expected alice's record to keep its owner and approval")
	}
}
