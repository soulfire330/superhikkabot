package honcho

import (
	"context"
	"testing"
	"time"
)

type fakeAPI struct {
	sessions []string
	added    map[string][]string
	messages []Message
	existing map[int64]bool
}

func (f *fakeAPI) EnsureSession(_ context.Context, sessionID string, _ map[string]PeerConfig) error {
	f.sessions = append(f.sessions, sessionID)
	return nil
}

func (f *fakeAPI) AddPeers(_ context.Context, sessionID string, peers map[string]PeerConfig) error {
	if f.added == nil {
		f.added = make(map[string][]string)
	}
	for id := range peers {
		f.added[sessionID] = append(f.added[sessionID], id)
	}
	return nil
}

func (f *fakeAPI) CreateMessages(_ context.Context, _ string, messages []Message) ([]Message, error) {
	f.messages = append(f.messages, messages...)
	return messages, nil
}

func (f *fakeAPI) FindMessages(_ context.Context, _ string, filters map[string]any) ([]Message, error) {
	meta, _ := filters["metadata"].(map[string]any)
	id, _ := meta["tg_message_id"].(int)
	if f.existing[int64(id)] {
		return []Message{{ID: "exists"}}, nil
	}
	return nil, nil
}

func (f *fakeAPI) UpdatePeer(_ context.Context, _ string, _ map[string]any) error {
	return nil
}

func newTestRecorder(t *testing.T, api api) *Recorder {
	t.Helper()
	recorder, err := NewRecorder(RecorderConfig{
		ChatID:     -1001,
		Workspace:  "test",
		BotPeer:    "bot",
		SessionGap: 6 * time.Hour,
		Dir:        t.TempDir(),
	}, api)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	t.Cleanup(recorder.Close)
	return recorder
}

func TestSessionRotation(t *testing.T) {
	api := &fakeAPI{}
	recorder := newTestRecorder(t, api)

	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	recorder.Enqueue(Event{Kind: "human", ChatID: -1001, MessageID: 1, PeerID: "111", Name: "Вася", Text: "привет", CreatedAt: base})
	recorder.Enqueue(Event{Kind: "human", ChatID: -1001, MessageID: 2, PeerID: "111", Text: "ещё", CreatedAt: base.Add(7 * time.Hour)})

	if err := recorder.drain(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if len(api.sessions) != 2 {
		t.Fatalf("сессий = %d, ожидалось 2: %v", len(api.sessions), api.sessions)
	}
	if len(api.messages) != 2 {
		t.Fatalf("сообщений = %d, ожидалось 2", len(api.messages))
	}
	if api.messages[0].Metadata["tg_message_id"] != 1 {
		t.Errorf("metadata первого: %+v", api.messages[0].Metadata)
	}
	if recorder.current.Offset == 0 {
		t.Error("offset не сдвинулся")
	}
}

func TestSessionKeepsPeerJoined(t *testing.T) {
	api := &fakeAPI{}
	recorder := newTestRecorder(t, api)

	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	recorder.Enqueue(Event{Kind: "human", ChatID: -1001, MessageID: 1, PeerID: "111", Name: "Вася", Text: "раз", CreatedAt: base})
	recorder.Enqueue(Event{Kind: "human", ChatID: -1001, MessageID: 2, PeerID: "222", Name: "Петя", Text: "два", CreatedAt: base.Add(time.Hour)})

	if err := recorder.drain(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if len(api.sessions) != 1 {
		t.Fatalf("сессий = %d, ожидалась 1", len(api.sessions))
	}
	added := api.added[api.sessions[0]]
	if len(added) != 1 || added[0] != "222" {
		t.Errorf("добавленные peers = %v", added)
	}
}

func TestStatePersists(t *testing.T) {
	dir := t.TempDir()
	api := &fakeAPI{}
	cfg := RecorderConfig{ChatID: -1001, Workspace: "test", BotPeer: "bot", SessionGap: 6 * time.Hour, Dir: dir}

	first, err := NewRecorder(cfg, api)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	first.Enqueue(Event{Kind: "human", ChatID: -1001, MessageID: 1, PeerID: "111", Text: "привет", CreatedAt: time.Now()})
	if err := first.drain(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	session := first.current.SessionID
	offset := first.current.Offset
	first.Close()

	second, err := NewRecorder(cfg, api)
	if err != nil {
		t.Fatalf("NewRecorder 2: %v", err)
	}
	defer second.Close()

	if second.current.SessionID != session {
		t.Errorf("session = %q, ожидалась %q", second.current.SessionID, session)
	}
	if second.current.Offset != offset {
		t.Errorf("offset = %d, ожидался %d", second.current.Offset, offset)
	}
	if !second.recover {
		t.Error("recover должен включаться при непустом offset")
	}
}

func TestSkipExistingAdvancesOffset(t *testing.T) {
	api := &fakeAPI{existing: map[int64]bool{1: true}}
	recorder := newTestRecorder(t, api)

	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	recorder.Enqueue(Event{Kind: "human", ChatID: -1001, MessageID: 1, PeerID: "111", Text: "старое", CreatedAt: base})
	recorder.Enqueue(Event{Kind: "human", ChatID: -1001, MessageID: 2, PeerID: "111", Text: "новое", CreatedAt: base.Add(time.Minute)})

	// Имитируем состояние после рестарта: сессия уже есть, сообщение 1 доставлено.
	recorder.current.SessionID = sessionID(-1001, base)
	recorder.current.LastAt = base
	recorder.current.Peers = []string{"111", "bot"}

	pending, err := recorder.pending()
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	left, err := recorder.skipExisting(pending)
	if err != nil {
		t.Fatalf("skipExisting: %v", err)
	}
	if len(left) != 1 || left[0].event.MessageID != 2 {
		t.Fatalf("осталось %d событий, ожидалось одно с id=2", len(left))
	}
	if recorder.current.Offset == 0 {
		t.Error("offset не сдвинулся после пропуска дубля")
	}
}

func TestTransient(t *testing.T) {
	for _, text := range []string{"", "⏳ Working…", "Building myself with the new changes…", "✅ Deploy succeeded", "⚠️ ошибка"} {
		if !transient(text) {
			t.Errorf("transient(%q) = false", text)
		}
	}
	if transient("обычный ответ") {
		t.Error("обычный ответ признан служебным")
	}
}

func TestMessageForMetadata(t *testing.T) {
	message := messageFor(Event{
		Kind:      "human",
		ChatID:    -1001,
		MessageID: 42,
		PeerID:    "111",
		Name:      "Вася",
		Username:  "vasya",
		Text:      "привет",
		CreatedAt: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC),
		ReplyTo:   41,
		ThreadID:  7,
		MediaType: "photo",
		Forward:   map[string]any{"type": "channel", "chat_id": int64(-100), "chat_title": "News"},
		EditDate:  time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC),
	})
	if message.Metadata["tg_chat_id"] != int64(-1001) || message.Metadata["tg_message_id"] != 42 {
		t.Errorf("metadata: %+v", message.Metadata)
	}
	if message.Metadata["reply_to"] != 41 || message.Metadata["thread_id"] != 7 {
		t.Errorf("reply/thread: %+v", message.Metadata)
	}
	if message.Metadata["media_type"] != "photo" {
		t.Errorf("media_type: %+v", message.Metadata)
	}
	forward, _ := message.Metadata["forward_from"].(map[string]any)
	if forward["type"] != "channel" || forward["chat_title"] != "News" {
		t.Errorf("forward_from: %+v", message.Metadata["forward_from"])
	}
	if message.Metadata["edited"] != true || message.Metadata["edit_date"] != "2026-12-07T11:00:00Z" {
		t.Errorf("edit metadata: %+v", message.Metadata)
	}
	if message.CreatedAt != "2026-12-07T10:00:00Z" {
		t.Errorf("created_at = %q", message.CreatedAt)
	}
}
