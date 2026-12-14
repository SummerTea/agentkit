package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/SummerTea/agentkit/internal/builtin"
	"github.com/SummerTea/agentkit/internal/datastream"
	"github.com/SummerTea/agentkit/internal/engine"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

func TestServerRateLimitAndSessionOwnership(t *testing.T) {
	sessions := map[string]*SessionSummary{
		"s-alice": {
			ID:        "s-alice",
			ActorID:   "alice",
			CreatedAt: time.Now().UTC(),
			UpdatedAt: time.Now().UTC(),
			Messages: []SessionMessage{
				{ID: "m1", Role: "user", Content: "hi"},
			},
		},
	}

	h, err := New(Dependencies{
		AgentName:                 "test",
		UI:                        UIConfigPayload{DisableUI: true},
		MaxConcurrentRunsPerActor: 2,
		RateLimitPerMinute:        1,
		ResolveActor: func(_ context.Context, r *http.Request) (ActorInfo, error) {
			switch r.Header.Get("X-Actor") {
			case "alice":
				return ActorInfo{ID: "alice", Name: "Alice"}, nil
			case "bob":
				return ActorInfo{ID: "bob", Name: "Bob"}, nil
			default:
				return ActorInfo{}, http.ErrNoCookie
			}
		},
		BuildPrompt: func(_ context.Context, _ ActorInfo, _ map[string]any) (string, error) {
			return "sys", nil
		},
		GetSession: func(_ context.Context, id string) (*SessionSummary, bool, error) {
			s, ok := sessions[id]
			return s, ok, nil
		},
		DeleteSession: func(_ context.Context, id, actorID string) error {
			s, ok := sessions[id]
			if !ok {
				return nil
			}
			if s.ActorID != actorID {
				return ErrForbidden
			}
			delete(sessions, id)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	// 1. Alice can read her own session.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/s-alice", nil)
	req.Header.Set("X-Actor", "alice")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"s-alice"`) {
		t.Fatalf("alice get own session: got %d (%s)", rec.Code, rec.Body.String())
	}

	// 2. Bob cannot read or delete Alice's session (403 Forbidden).
	recBobGet := httptest.NewRecorder()
	reqBobGet := httptest.NewRequest(http.MethodGet, "/api/sessions/s-alice", nil)
	reqBobGet.Header.Set("X-Actor", "bob")
	h.ServeHTTP(recBobGet, reqBobGet)
	if recBobGet.Code != http.StatusForbidden {
		t.Fatalf("bob get alice session: expected 403, got %d", recBobGet.Code)
	}

	recBobDel := httptest.NewRecorder()
	reqBobDel := httptest.NewRequest(http.MethodDelete, "/api/sessions/s-alice", nil)
	reqBobDel.Header.Set("X-Actor", "bob")
	h.ServeHTTP(recBobDel, reqBobDel)
	if recBobDel.Code != http.StatusForbidden {
		t.Fatalf("bob delete alice session: expected 403, got %d", recBobDel.Code)
	}

	// 3. Alice can delete her own session (204 No Content).
	recAliceDel := httptest.NewRecorder()
	reqAliceDel := httptest.NewRequest(http.MethodDelete, "/api/sessions/s-alice", nil)
	reqAliceDel.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recAliceDel, reqAliceDel)
	if recAliceDel.Code != http.StatusNoContent {
		t.Fatalf("alice delete own session: expected 204, got %d", recAliceDel.Code)
	}

	// 4. Rate limit: RateLimitPerMinute=1 -> 1st POST consumes quota (returns 503 because Engine is nil),
	// 2nd POST within 1 minute returns 429 Too Many Requests.
	body := `{"id":"t1","messages":[{"id":"m1","role":"user","parts":[{"type":"text","text":"hi"}]}]}`
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	req1.Header.Set("X-Actor", "alice")
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("first POST expected 503 (nil engine), got %d", rec1.Code)
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	req2.Header.Set("X-Actor", "alice")
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second POST expected 429 rate limit, got %d (%s)", rec2.Code, rec2.Body.String())
	}
}

type captureServerModel struct {
	seenUserMsgs []string
}

func (m *captureServerModel) Generate(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	for i := len(input) - 1; i >= 0; i-- {
		if input[i].Role == schema.User {
			m.seenUserMsgs = append(m.seenUserMsgs, input[i].Content)
			break
		}
	}
	return schema.AssistantMessage("ok", nil), nil
}

func (m *captureServerModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](2)
	go func() {
		defer sw.Close()
		sw.Send(msg, nil)
	}()
	return sr, nil
}

func (m *captureServerModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func TestServerUploadRoutesSecurityAndTurnTimeInjection(t *testing.T) {
	root := t.TempDir()
	uploads, err := builtin.NewUploadStore(builtin.UploadConfig{
		RootDir:            root,
		MaxFileBytes:       2048,
		MaxFilesPerRequest: 3,
		AllowedExtensions:  []string{".png", ".html", ".log"},
	})
	if err != nil {
		t.Fatalf("NewUploadStore failed: %v", err)
	}

	curTime := time.Date(2026, 12, 8, 15, 30, 0, 0, time.FixedZone("CST", 8*3600))
	mockModel := &captureServerModel{}
	eng := engine.NewWithModel(mockModel)

	h, err := New(Dependencies{
		AgentName: "upload-srv",
		UI:        UIConfigPayload{DisableUI: true},
		Uploads:   uploads,
		Now:       func() time.Time { return curTime },
		GetEngine: func() *engine.Engine { return eng },
		GetTools:  func(context.Context, ActorInfo) []engine.ToolSpec { return nil },
		GetSession: func(_ context.Context, _ string) (*SessionSummary, bool, error) {
			return nil, false, nil
		},
		ResolveActor: func(_ context.Context, r *http.Request) (ActorInfo, error) {
			switch r.Header.Get("X-Actor") {
			case "alice":
				return ActorInfo{ID: "alice", Name: "Alice"}, nil
			case "bob":
				return ActorInfo{ID: "bob", Name: "Bob"}, nil
			default:
				return ActorInfo{}, http.ErrNoCookie
			}
		},
		BuildPrompt: func(_ context.Context, _ ActorInfo, _ map[string]any) (string, error) {
			return "sys", nil
		},
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}

	// 1. Multipart upload with PNG + HTML
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("sessionId", "s-up-1")
	wImg, _ := mw.CreateFormFile("files", "diagram.png")
	_, _ = wImg.Write(pngBytes)
	wHTML, _ := mw.CreateFormFile("files", "report.html")
	_, _ = wHTML.Write([]byte("<script>alert(1)</script>"))
	_ = mw.Close()

	recUp := httptest.NewRecorder()
	reqUp := httptest.NewRequest(http.MethodPost, "/api/uploads", &mp)
	reqUp.Header.Set("Content-Type", mw.FormDataContentType())
	reqUp.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recUp, reqUp)
	if recUp.Code != http.StatusOK {
		t.Fatalf("POST /api/uploads failed: %d %s", recUp.Code, recUp.Body.String())
	}
	var upResp struct {
		Attachments []datastream.WorkspaceAttachment `json:"attachments"`
	}
	if err := json.Unmarshal(recUp.Body.Bytes(), &upResp); err != nil || len(upResp.Attachments) != 2 {
		t.Fatalf("unexpected upload response: err=%v body=%s", err, recUp.Body.String())
	}
	pngAtt, htmlAtt := upResp.Attachments[0], upResp.Attachments[1]

	// 2. GET image serves inline with nosniff + sandbox CSP; GET html forces attachment + octet-stream.
	recGetImg := httptest.NewRecorder()
	reqGetImg := httptest.NewRequest(http.MethodGet, "/api/uploads/"+pngAtt.Path, nil)
	reqGetImg.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recGetImg, reqGetImg)
	if recGetImg.Code != http.StatusOK ||
		recGetImg.Header().Get("X-Content-Type-Options") != "nosniff" ||
		recGetImg.Header().Get("Content-Security-Policy") != "sandbox" ||
		!strings.HasPrefix(recGetImg.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("unexpected GET image headers: code=%d hdr=%v", recGetImg.Code, recGetImg.Header())
	}

	recGetHTML := httptest.NewRecorder()
	reqGetHTML := httptest.NewRequest(http.MethodGet, "/api/uploads/"+htmlAtt.Path, nil)
	reqGetHTML.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recGetHTML, reqGetHTML)
	if recGetHTML.Code != http.StatusOK ||
		!strings.HasPrefix(recGetHTML.Header().Get("Content-Disposition"), "attachment") ||
		recGetHTML.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("unexpected GET html headers: code=%d hdr=%v", recGetHTML.Code, recGetHTML.Header())
	}

	// Cross-actor GET/DELETE -> 403; traversal -> 400.
	recBobGet := httptest.NewRecorder()
	reqBobGet := httptest.NewRequest(http.MethodGet, "/api/uploads/"+pngAtt.Path, nil)
	reqBobGet.Header.Set("X-Actor", "bob")
	h.ServeHTTP(recBobGet, reqBobGet)
	if recBobGet.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-actor GET, got %d", recBobGet.Code)
	}

	recTrav := httptest.NewRecorder()
	reqTrav := httptest.NewRequest(http.MethodGet, "/api/uploads/../secret.txt", nil)
	reqTrav.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recTrav, reqTrav)
	if recTrav.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for traversal GET, got %d", recTrav.Code)
	}

	// 3. Disallowed extension -> 400; oversized -> 413.
	var badExt bytes.Buffer
	mwBad := multipart.NewWriter(&badExt)
	wSh, _ := mwBad.CreateFormFile("file", "run.sh")
	_, _ = wSh.Write([]byte("echo hi"))
	_ = mwBad.Close()
	recBadExt := httptest.NewRecorder()
	reqBadExt := httptest.NewRequest(http.MethodPost, "/api/uploads", &badExt)
	reqBadExt.Header.Set("Content-Type", mwBad.FormDataContentType())
	reqBadExt.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recBadExt, reqBadExt)
	if recBadExt.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for disallowed ext, got %d (%s)", recBadExt.Code, recBadExt.Body.String())
	}

	var bigBuf bytes.Buffer
	mwBig := multipart.NewWriter(&bigBuf)
	wBig, _ := mwBig.CreateFormFile("file", "big.log")
	_, _ = wBig.Write(bytes.Repeat([]byte("X"), 3000))
	_ = mwBig.Close()
	recBig := httptest.NewRecorder()
	reqBig := httptest.NewRequest(http.MethodPost, "/api/uploads", &bigBuf)
	reqBig.Header.Set("Content-Type", mwBig.FormDataContentType())
	reqBig.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized upload, got %d (%s)", recBig.Code, recBig.Body.String())
	}

	// 4. DELETE /api/uploads/... (403 for bob, 204 for alice, 404 after).
	recBobDel := httptest.NewRecorder()
	reqBobDel := httptest.NewRequest(http.MethodDelete, "/api/uploads/"+htmlAtt.Path, nil)
	reqBobDel.Header.Set("X-Actor", "bob")
	h.ServeHTTP(recBobDel, reqBobDel)
	if recBobDel.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-actor DELETE, got %d", recBobDel.Code)
	}

	recDel := httptest.NewRecorder()
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/uploads/"+htmlAtt.Path, nil)
	reqDel.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for owner DELETE, got %d", recDel.Code)
	}

	recDelAgain := httptest.NewRecorder()
	reqDelAgain := httptest.NewRequest(http.MethodDelete, "/api/uploads/"+htmlAtt.Path, nil)
	reqDelAgain.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recDelAgain, reqDelAgain)
	if recDelAgain.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", recDelAgain.Code)
	}

	// 5. /api/chat injects Dependencies.Now per turn.
	chatBody, _ := json.Marshal(map[string]any{
		"id": "s-up-1",
		"messages": []map[string]any{
			{"id": "u1", "role": "user", "parts": []map[string]string{{"type": "text", "text": "what time is it?"}}},
		},
	})
	recChat := httptest.NewRecorder()
	reqChat := httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(chatBody))
	reqChat.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recChat, reqChat)
	if recChat.Code != http.StatusOK || len(mockModel.seenUserMsgs) != 1 || !strings.Contains(mockModel.seenUserMsgs[0], "2026-12-08T15:30:00+08:00") {
		t.Fatalf("expected server Now timestamp injected into chat turn, code=%d seen=%v", recChat.Code, mockModel.seenUserMsgs)
	}

	// 6. Handler without GetSession fails closed with 501.
	hNoStore, err := New(Dependencies{
		UI:           UIConfigPayload{DisableUI: true},
		GetEngine:    func() *engine.Engine { return eng },
		ResolveActor: func(_ context.Context, _ *http.Request) (ActorInfo, error) { return ActorInfo{ID: "alice"}, nil },
		BuildPrompt:  func(_ context.Context, _ ActorInfo, _ map[string]any) (string, error) { return "sys", nil },
	})
	if err != nil {
		t.Fatalf("server.New no-store failed: %v", err)
	}
	recNoStore := httptest.NewRecorder()
	hNoStore.ServeHTTP(recNoStore, httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(chatBody)))
	if recNoStore.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501 when GetSession is nil, got %d %s", recNoStore.Code, recNoStore.Body.String())
	}
}

func TestMountPrefixRedirectSelfContainedCSPAndEmbedWidget(t *testing.T) {
	uifs := fstest.MapFS{
		"ui/dist/index.html":    &fstest.MapFile{Data: []byte("<!doctype html><html><head></head><body>ok</body></html>")},
		"ui/dist/assets/app.js": &fstest.MapFile{Data: []byte("console.log('ok');")},
	}

	newMounted := func(frameAncestors string) http.Handler {
		h, err := New(Dependencies{
			AgentName:      "csp-test",
			UIFS:           uifs,
			FrameAncestors: frameAncestors,
		})
		if err != nil {
			t.Fatalf("server.New: %v", err)
		}
		stripped := http.StripPrefix("/api/v1/gatex/ops-agent", h)
		// Simulate strict outer host middleware setting X-Frame-Options: DENY and frame-ancestors 'none'.
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'nonce-host'; frame-ancestors 'none'")
			stripped.ServeHTTP(w, r)
		})
	}

	// 1. Subpath without trailing slash preserves full mount prefix on 301 redirect.
	sameOrigin := newMounted("'self'")
	recRedir := httptest.NewRecorder()
	sameOrigin.ServeHTTP(recRedir, httptest.NewRequest(http.MethodGet, "/api/v1/gatex/ops-agent/chat?theme=light", nil))
	if recRedir.Code != http.StatusMovedPermanently || recRedir.Header().Get("Location") != "/api/v1/gatex/ops-agent/chat/?theme=light" {
		t.Fatalf("expected prefix-preserving redirect, got code=%d loc=%q", recRedir.Code, recRedir.Header().Get("Location"))
	}

	// 2. Same-origin UI overrides outer host X-Frame-Options: DENY and frame-ancestors 'none' with self-contained CSP.
	recUI := httptest.NewRecorder()
	sameOrigin.ServeHTTP(recUI, httptest.NewRequest(http.MethodGet, "/api/v1/gatex/ops-agent/", nil))
	if recUI.Code != http.StatusOK {
		t.Fatalf("UI GET failed: %d", recUI.Code)
	}
	if got := recUI.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Fatalf("expected X-Frame-Options SAMEORIGIN, got %q", got)
	}
	csp := recUI.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "script-src 'self'", "frame-ancestors 'self'", "media-src 'self' blob:"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP missing %q: %s", want, csp)
		}
	}
	if strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "nonce-host") {
		t.Fatalf("outer host CSP leaked into AgentKit UI CSP: %s", csp)
	}

	// 3. Cross-origin FrameAncestors removes outer host X-Frame-Options: DENY.
	crossOrigin := newMounted("https://console.example.com")
	recCross := httptest.NewRecorder()
	crossOrigin.ServeHTTP(recCross, httptest.NewRequest(http.MethodGet, "/api/v1/gatex/ops-agent/", nil))
	if got := recCross.Header().Get("X-Frame-Options"); got != "" {
		t.Fatalf("expected X-Frame-Options cleared for cross-origin FrameAncestors, got %q", got)
	}
	if !strings.Contains(recCross.Header().Get("Content-Security-Policy"), "frame-ancestors https://console.example.com") {
		t.Fatalf("expected cross-origin frame-ancestors, got %s", recCross.Header().Get("Content-Security-Policy"))
	}

	// 4. embed.js safety & inline bridge extensions.
	recJS := httptest.NewRecorder()
	sameOrigin.ServeHTTP(recJS, httptest.NewRequest(http.MethodGet, "/api/v1/gatex/ops-agent/embed.js", nil))
	if recJS.Code != http.StatusOK {
		t.Fatalf("embed.js status=%d", recJS.Code)
	}
	js := recJS.Body.String()
	if strings.Contains(js, "innerHTML") {
		t.Fatalf("embed.js must not use innerHTML with user-provided labels/titles")
	}
	for _, want := range []string{"textContent", "hideTrigger", "agentkit:unauthorized", "agentkit:forbidden", "agentkit:reset", "resetSession", `qs.set("sidebar"`} {
		if !strings.Contains(js, want) {
			t.Fatalf("embed.js missing %q", want)
		}
	}
}

func TestAcquireSessionSlotTimeoutAndOwnership(t *testing.T) {
	h, err := New(Dependencies{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.sessionWaitTimeout = 40 * time.Millisecond

	slotCtx, release1, status, _ := h.acquireSessionSlot(context.Background(), "s-1", "alice", false)
	if release1 == nil || status != 0 {
		t.Fatalf("expected initial slot acquisition, status=%d", status)
	}
	defer release1()

	// Cross-actor caller gets 403 immediately without canceling owner context.
	_, relBob, bobStatus, _ := h.acquireSessionSlot(context.Background(), "s-1", "bob", true)
	if relBob != nil || bobStatus != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-actor caller, got status=%d", bobStatus)
	}
	if slotCtx.Err() != nil {
		t.Fatalf("cross-actor caller unexpectedly canceled owner slot: %v", slotCtx.Err())
	}

	// Same-actor caller with cancelExisting=true signals cancel and returns 409 if slot is not released in time.
	_, rel2, status2, _ := h.acquireSessionSlot(context.Background(), "s-1", "alice", true)
	if rel2 != nil || status2 != http.StatusConflict {
		t.Fatalf("expected 409 when previous run ignores cancel past timeout, got status=%d", status2)
	}
	if slotCtx.Err() == nil {
		t.Fatal("expected same-actor caller with cancelExisting=true to cancel prior slotCtx")
	}

	// Once released, slot map cleans up and re-acquisition succeeds.
	release1()
	_, rel3, status3, _ := h.acquireSessionSlot(context.Background(), "s-1", "alice", false)
	if rel3 == nil || status3 != 0 {
		t.Fatalf("expected slot re-acquisition after release, status=%d", status3)
	}
	rel3()
}
