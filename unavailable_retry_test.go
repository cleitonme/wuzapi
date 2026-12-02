package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func newTestWAClient(userID string) *whatsmeow.Client {
	jid := types.NewJID(userID, types.DefaultUserServer)
	return &whatsmeow.Client{Store: &store.Device{ID: &jid}}
}

func normalUndecryptableEvent(id string) *events.UndecryptableMessage {
	return &events.UndecryptableMessage{Info: types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:   types.NewJID("5511999999999", types.DefaultUserServer),
			Sender: types.NewJID("5511888888888", types.DefaultUserServer),
		},
		ID: types.MessageID(id),
	}}
}

func resetUndecryptableRetryState(t *testing.T) {
	t.Helper()
	undecPending.Range(func(key, _ any) bool {
		if k, ok := key.(string); ok {
			undecGiveUp(k, "test_reset")
		}
		return true
	})
	undecPending.Range(func(key, _ any) bool {
		undecPending.Delete(key)
		return true
	})
	undecReqIndex.Range(func(key, _ any) bool {
		undecReqIndex.Delete(key)
		return true
	})
	undecMu.Lock()
	undecPerUser = make(map[string]int)
	undecLastSend = make(map[string]time.Time)
	undecMu.Unlock()
	undecryptableStats.total.Store(0)
	undecryptableStats.retrySent.Store(0)
	undecryptableStats.recovered.Store(0)
	undecryptableStats.gaveUp.Store(0)
	undecryptableStats.skipped.Store(0)
	undecryptableStats.pending.Store(0)
}

func withFastUndecryptableRetry(t *testing.T, delays []time.Duration, ttl time.Duration, maxAttempts int) {
	t.Helper()
	oldDelays := undecryptableRetryDelays
	oldTTL := undecryptablePendingTTL
	oldMax := undecryptableAutoRetryMaxAttempts
	oldJitter := undecryptableRetryJitterMax
	oldMin := undecryptableMinIntervalPerUser
	oldTimeout := undecryptableRequestTimeout

	undecryptableRetryDelays = delays
	undecryptablePendingTTL = ttl
	undecryptableAutoRetryMaxAttempts = maxAttempts
	undecryptableRetryJitterMax = 0
	undecryptableMinIntervalPerUser = 0
	undecryptableRequestTimeout = time.Second

	t.Cleanup(func() {
		resetUndecryptableRetryState(t)
		undecryptableRetryDelays = oldDelays
		undecryptablePendingTTL = oldTTL
		undecryptableAutoRetryMaxAttempts = oldMax
		undecryptableRetryJitterMax = oldJitter
		undecryptableMinIntervalPerUser = oldMin
		undecryptableRequestTimeout = oldTimeout
	})
}

type peerSendCall struct {
	userID string
	client messageSender
	to     types.JID
	msg    *waE2E.Message
	extra  []whatsmeow.SendRequestExtra
}

type peerSendRecorder struct {
	mu      sync.Mutex
	calls   []peerSendCall
	respond func(call int) (whatsmeow.SendResponse, error)
}

func (r *peerSendRecorder) install(t *testing.T) {
	t.Helper()
	old := sendPeerMessageWithRecovery
	sendPeerMessageWithRecovery = func(userID string, client messageSender, ctx context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		r.mu.Lock()
		n := len(r.calls)
		r.calls = append(r.calls, peerSendCall{userID: userID, client: client, to: to, msg: msg, extra: extra})
		fn := r.respond
		r.mu.Unlock()
		if fn != nil {
			return fn(n)
		}
		return whatsmeow.SendResponse{ID: types.MessageID(fmt.Sprintf("req-%d", n+1)), Timestamp: time.Now()}, nil
	}
	t.Cleanup(func() { sendPeerMessageWithRecovery = old })
}

func (r *peerSendRecorder) snapshot() []peerSendCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]peerSendCall, len(r.calls))
	copy(out, r.calls)
	return out
}

func waitUndecryptable(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timeout aguardando condição do auto-retry")
}

func TestOwnPrimaryJIDGuards(t *testing.T) {
	if _, err := ownPrimaryJID(nil); err == nil {
		t.Fatal("ownPrimaryJID(nil) deveria falhar")
	}
	if _, err := ownPrimaryJID(&whatsmeow.Client{}); err == nil {
		t.Fatal("ownPrimaryJID sem Store deveria falhar")
	}
	if _, err := ownPrimaryJID(&whatsmeow.Client{Store: &store.Device{}}); err == nil {
		t.Fatal("ownPrimaryJID sem ID deveria falhar")
	}
	client := newTestWAClient("5511")
	got, err := ownPrimaryJID(client)
	if err != nil {
		t.Fatalf("ownPrimaryJID: %v", err)
	}
	want := types.NewJID("5511", types.DefaultUserServer)
	if got != want {
		t.Fatalf("ownPrimaryJID = %s; want %s", got, want)
	}
}

func TestClassifyUndecryptable(t *testing.T) {
	base := func() *events.UndecryptableMessage {
		return normalUndecryptableEvent("msg-1")
	}
	cases := []struct {
		name   string
		evt    *events.UndecryptableMessage
		want   bool
		reason string
	}{
		{"nil", nil, false, "missing_id"},
		{"missing-id", &events.UndecryptableMessage{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: types.NewJID("1", types.DefaultUserServer), Sender: types.NewJID("2", types.DefaultUserServer)}}}, false, "missing_id"},
		{"missing-chat", func() *events.UndecryptableMessage { e := base(); e.Info.Chat = types.EmptyJID; return e }(), false, "missing_chat"},
		{"broadcast", func() *events.UndecryptableMessage {
			e := base()
			e.Info.Chat = types.NewJID("status", types.BroadcastServer)
			return e
		}(), false, "broadcast"},
		{"newsletter", func() *events.UndecryptableMessage {
			e := base()
			e.Info.Chat = types.NewJID("123", types.NewsletterServer)
			return e
		}(), false, "newsletter"},
		{"missing-sender", func() *events.UndecryptableMessage { e := base(); e.Info.Sender = types.EmptyJID; return e }(), false, "missing_sender"},
		{"view-once", func() *events.UndecryptableMessage {
			e := base()
			e.UnavailableType = events.UnavailableTypeViewOnce
			return e
		}(), false, "view_once"},
		{"sender-drop", func() *events.UndecryptableMessage {
			e := base()
			e.UnavailableType = events.UnavailableTypeSenderDrop
			return e
		}(), false, "sender_drop"},
		{"normal", base(), true, ""},
		{"unavailable", func() *events.UndecryptableMessage { e := base(); e.IsUnavailable = true; return e }(), true, ""},
		{"decrypt-fail-hide", func() *events.UndecryptableMessage { e := base(); e.DecryptFailMode = events.DecryptFailHide; return e }(), true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := classifyUndecryptable(tc.evt)
			if got != tc.want || reason != tc.reason {
				t.Fatalf("classifyUndecryptable = (%v, %q); want (%v, %q)", got, reason, tc.want, tc.reason)
			}
		})
	}
}

func TestSendUnavailableMessageRequestTargetsOwnPrimaryJID(t *testing.T) {
	resetUndecryptableRetryState(t)
	rec := &peerSendRecorder{}
	rec.install(t)

	userID := "user-peer-target"
	client := newTestWAClient(userID)
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	sender := types.NewJID("5511888888888", types.DefaultUserServer)

	resp, err := sendUnavailableMessageRequest(userID, client, chat, sender, "msg-1", time.Second)
	if err != nil {
		t.Fatalf("sendUnavailableMessageRequest: %v", err)
	}
	if resp.ID == "" {
		t.Fatal("request ID vazio")
	}

	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d; want 1", len(calls))
	}
	wantTo := types.NewJID(userID, types.DefaultUserServer)
	if calls[0].to != wantTo {
		t.Fatalf("peer target = %s; want %s", calls[0].to, wantTo)
	}
	if len(calls[0].extra) != 1 || !calls[0].extra[0].Peer {
		t.Fatalf("extra = %+v; want Peer=true", calls[0].extra)
	}
	pm := calls[0].msg.GetProtocolMessage()
	if pm == nil || pm.GetPeerDataOperationRequestMessage() == nil {
		t.Fatal("mensagem não é um peer data operation request")
	}
	reqs := pm.GetPeerDataOperationRequestMessage().GetPlaceholderMessageResendRequest()
	if len(reqs) != 1 || reqs[0].GetMessageKey().GetID() != "msg-1" {
		t.Fatalf("placeholder resend request inesperado: %+v", reqs)
	}
}

func TestScheduleSkipsPermanentFailures(t *testing.T) {
	resetUndecryptableRetryState(t)
	rec := &peerSendRecorder{respond: func(int) (whatsmeow.SendResponse, error) {
		t.Errorf("envio inesperado para falha permanente")
		return whatsmeow.SendResponse{}, nil
	}}
	rec.install(t)
	withFastUndecryptableRetry(t, []time.Duration{0}, 2*time.Second, 1)

	userID := "user-skip-permanent"
	client := newTestWAClient(userID)
	mycli := &MyClient{userID: userID, WAClient: client}

	base := func() *events.UndecryptableMessage { return normalUndecryptableEvent("msg-skip") }
	evts := []*events.UndecryptableMessage{
		func() *events.UndecryptableMessage {
			e := base()
			e.UnavailableType = events.UnavailableTypeViewOnce
			return e
		}(),
		func() *events.UndecryptableMessage {
			e := base()
			e.UnavailableType = events.UnavailableTypeSenderDrop
			return e
		}(),
		func() *events.UndecryptableMessage {
			e := base()
			e.Info.Chat = types.NewJID("status", types.BroadcastServer)
			return e
		}(),
		func() *events.UndecryptableMessage {
			e := base()
			e.Info.Chat = types.NewJID("123", types.NewsletterServer)
			return e
		}(),
		func() *events.UndecryptableMessage { e := base(); e.Info.Sender = types.EmptyJID; return e }(),
		func() *events.UndecryptableMessage { e := base(); e.Info.Chat = types.EmptyJID; return e }(),
		func() *events.UndecryptableMessage { e := base(); e.Info.ID = ""; return e }(),
	}
	for _, evt := range evts {
		scheduleUnavailableAutoRetry(mycli, evt)
	}
	if got := undecryptableStats.skipped.Load(); got != uint64(len(evts)) {
		t.Fatalf("skipped = %d; want %d", got, len(evts))
	}
	if got := undecryptableStats.total.Load(); got != 0 {
		t.Fatalf("total = %d; want 0", got)
	}
	if got := undecryptableStats.pending.Load(); got != 0 {
		t.Fatalf("pending = %d; want 0", got)
	}
	if got := len(rec.snapshot()); got != 0 {
		t.Fatalf("sends = %d; want 0", got)
	}
}

func TestScheduleSkipsWhenAutomaticRerequestEnabled(t *testing.T) {
	resetUndecryptableRetryState(t)
	rec := &peerSendRecorder{respond: func(int) (whatsmeow.SendResponse, error) {
		t.Errorf("envio inesperado com AutomaticMessageRerequestFromPhone=true")
		return whatsmeow.SendResponse{}, nil
	}}
	rec.install(t)
	withFastUndecryptableRetry(t, []time.Duration{0}, 2*time.Second, 1)

	userID := "user-auto-rerequest"
	client := newTestWAClient(userID)
	client.AutomaticMessageRerequestFromPhone = true
	mycli := &MyClient{userID: userID, WAClient: client}

	scheduleUnavailableAutoRetry(mycli, normalUndecryptableEvent("msg-auto"))

	if got := undecryptableStats.skipped.Load(); got != 1 {
		t.Fatalf("skipped = %d; want 1", got)
	}
	if got := undecryptableStats.total.Load(); got != 0 {
		t.Fatalf("total = %d; want 0", got)
	}
	if got := len(rec.snapshot()); got != 0 {
		t.Fatalf("sends = %d; want 0", got)
	}
}

func TestScheduleRecoversOnFirstAttempt(t *testing.T) {
	resetUndecryptableRetryState(t)
	rec := &peerSendRecorder{}
	rec.install(t)
	withFastUndecryptableRetry(t, []time.Duration{0}, 2*time.Second, 1)

	userID := "user-recover-first"
	client := newTestWAClient(userID)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
	mycli := &MyClient{userID: userID, WAClient: client}

	evt := normalUndecryptableEvent("msg-recover")
	scheduleUnavailableAutoRetry(mycli, evt)

	waitUndecryptable(t, 3*time.Second, func() bool {
		return undecryptableStats.retrySent.Load() == 1
	})
	if got := undecryptableStats.pending.Load(); got != 1 {
		t.Fatalf("pending = %d; want 1 antes do recovery", got)
	}

	markUnavailableRecovered(userID, string(evt.Info.ID), "")
	waitUndecryptable(t, 3*time.Second, func() bool {
		return undecryptableStats.recovered.Load() == 1
	})
	if got := undecryptableStats.pending.Load(); got != 0 {
		t.Fatalf("pending = %d; want 0 após recovery", got)
	}
	if got := undecryptableStats.gaveUp.Load(); got != 0 {
		t.Fatalf("gaveUp = %d; want 0", got)
	}
	if got := len(rec.snapshot()); got != 1 {
		t.Fatalf("sends = %d; want 1", got)
	}
}

func TestScheduleTransientThenSuccess(t *testing.T) {
	resetUndecryptableRetryState(t)
	var calls atomic.Int64
	rec := &peerSendRecorder{respond: func(int) (whatsmeow.SendResponse, error) {
		if calls.Add(1) == 1 {
			return whatsmeow.SendResponse{}, errors.New("transient")
		}
		return whatsmeow.SendResponse{ID: "req-ok", Timestamp: time.Now()}, nil
	}}
	rec.install(t)
	withFastUndecryptableRetry(t, []time.Duration{0, 20 * time.Millisecond}, 2*time.Second, 2)

	userID := "user-transient"
	client := newTestWAClient(userID)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
	mycli := &MyClient{userID: userID, WAClient: client}

	evt := normalUndecryptableEvent("msg-transient")
	scheduleUnavailableAutoRetry(mycli, evt)

	waitUndecryptable(t, 3*time.Second, func() bool {
		return undecryptableStats.retrySent.Load() == 1
	})
	if got := calls.Load(); got != 2 {
		t.Fatalf("tentativas = %d; want 2", got)
	}

	markUnavailableRecovered(userID, "", "req-ok")
	waitUndecryptable(t, 3*time.Second, func() bool {
		return undecryptableStats.recovered.Load() == 1
	})
	if got := undecryptableStats.pending.Load(); got != 0 {
		t.Fatalf("pending = %d; want 0", got)
	}
}

func TestScheduleGivesUpAfterAttempts(t *testing.T) {
	resetUndecryptableRetryState(t)
	rec := &peerSendRecorder{respond: func(int) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{}, errors.New("always")
	}}
	rec.install(t)
	withFastUndecryptableRetry(t, []time.Duration{0, 20 * time.Millisecond}, 500*time.Millisecond, 2)

	userID := "user-giveup"
	client := newTestWAClient(userID)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
	mycli := &MyClient{userID: userID, WAClient: client}

	scheduleUnavailableAutoRetry(mycli, normalUndecryptableEvent("msg-giveup"))

	waitUndecryptable(t, 3*time.Second, func() bool {
		return undecryptableStats.gaveUp.Load() == 1
	})
	if got := undecryptableStats.pending.Load(); got != 0 {
		t.Fatalf("pending = %d; want 0", got)
	}
	if got := undecryptableStats.recovered.Load(); got != 0 {
		t.Fatalf("recovered = %d; want 0", got)
	}
	if got := len(rec.snapshot()); got != 2 {
		t.Fatalf("sends = %d; want 2", got)
	}
}

func TestScheduleIsIdempotent(t *testing.T) {
	resetUndecryptableRetryState(t)
	rec := &peerSendRecorder{respond: func(int) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{}, errors.New("stays pending")
	}}
	rec.install(t)
	withFastUndecryptableRetry(t, []time.Duration{0}, 2*time.Second, 1)

	userID := "user-idempotent"
	client := newTestWAClient(userID)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
	mycli := &MyClient{userID: userID, WAClient: client}
	evt := normalUndecryptableEvent("msg-idempotent")

	scheduleUnavailableAutoRetry(mycli, evt)
	scheduleUnavailableAutoRetry(mycli, evt)
	scheduleUnavailableAutoRetry(mycli, evt)

	waitUndecryptable(t, 3*time.Second, func() bool {
		return len(rec.snapshot()) == 1
	})
	time.Sleep(20 * time.Millisecond)

	if got := undecryptableStats.total.Load(); got != 1 {
		t.Fatalf("total = %d; want 1", got)
	}
	if got := undecryptableStats.pending.Load(); got != 1 {
		t.Fatalf("pending = %d; want 1", got)
	}
	if got := len(rec.snapshot()); got != 1 {
		t.Fatalf("sends = %d; want 1", got)
	}
}

func TestScheduleConcurrentIsSinglePending(t *testing.T) {
	resetUndecryptableRetryState(t)
	rec := &peerSendRecorder{respond: func(int) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{}, errors.New("stays pending")
	}}
	rec.install(t)
	withFastUndecryptableRetry(t, []time.Duration{0}, 2*time.Second, 1)

	userID := "user-concurrent"
	client := newTestWAClient(userID)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
	mycli := &MyClient{userID: userID, WAClient: client}
	evt := normalUndecryptableEvent("msg-concurrent")

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scheduleUnavailableAutoRetry(mycli, evt)
		}()
	}
	wg.Wait()

	waitUndecryptable(t, 3*time.Second, func() bool {
		return len(rec.snapshot()) == 1
	})

	if got := undecryptableStats.total.Load(); got != 1 {
		t.Fatalf("total = %d; want 1", got)
	}
	if got := undecryptableStats.pending.Load(); got != 1 {
		t.Fatalf("pending = %d; want 1", got)
	}
	undecMu.Lock()
	perUser := undecPerUser[userID]
	undecMu.Unlock()
	if perUser != 1 {
		t.Fatalf("undecPerUser = %d; want 1", perUser)
	}
}

func TestMarkUnavailableRecoveredUsesCompositeRequestKey(t *testing.T) {
	resetUndecryptableRetryState(t)
	rec := &peerSendRecorder{}
	rec.install(t)
	withFastUndecryptableRetry(t, []time.Duration{0}, 2*time.Second, 1)

	userID := "user-request-key"
	client := newTestWAClient(userID)
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
	mycli := &MyClient{userID: userID, WAClient: client}

	scheduleUnavailableAutoRetry(mycli, normalUndecryptableEvent("msg-request-key"))
	waitUndecryptable(t, 3*time.Second, func() bool {
		return undecryptableStats.retrySent.Load() == 1
	})

	// Outro usuário não pode resolver o pendente.
	markUnavailableRecovered("other-user", "", "req-1")
	if got := undecryptableStats.recovered.Load(); got != 0 {
		t.Fatalf("recovered = %d; want 0 para outro usuário", got)
	}
	if got := undecryptableStats.pending.Load(); got != 1 {
		t.Fatalf("pending = %d; want 1 após tentativa de outro usuário", got)
	}

	markUnavailableRecovered(userID, "", "req-1")
	waitUndecryptable(t, 3*time.Second, func() bool {
		return undecryptableStats.recovered.Load() == 1
	})
	if got := undecryptableStats.pending.Load(); got != 0 {
		t.Fatalf("pending = %d; want 0", got)
	}
	if _, ok := undecReqIndex.Load(undecReqKey(userID, "req-1")); ok {
		t.Fatal("índice de request ID não foi limpo")
	}
}
