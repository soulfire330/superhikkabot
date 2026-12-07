package honcho

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Event — одно сообщение, которое надо записать в Honcho.
type Event struct {
	Kind      string         `json:"kind"` // human | bot
	ChatID    int64          `json:"chat_id"`
	MessageID int            `json:"message_id"`
	PeerID    string         `json:"peer_id"`
	Name      string         `json:"name,omitempty"`
	Username  string         `json:"username,omitempty"`
	Text      string         `json:"text"`
	CreatedAt time.Time      `json:"created_at"`
	ReplyTo   int            `json:"reply_to,omitempty"`
	ThreadID  int            `json:"thread_id,omitempty"`
	MediaType string         `json:"media_type,omitempty"`
	Forward   map[string]any `json:"forward_from,omitempty"`
	EditDate  time.Time      `json:"edit_date,omitempty"`
}

// RecorderConfig — параметры очереди одного чата.
type RecorderConfig struct {
	ChatID     int64
	Workspace  string
	BotPeer    string
	SessionGap time.Duration
	Dir        string
	Logger     *log.Logger
}

// State — состояние очереди, переживающее перезапуск.
type State struct {
	SessionID string            `json:"session_id"`
	LastAt    time.Time         `json:"last_at"`
	Offset    int64             `json:"offset"`
	Peers     []string          `json:"peers,omitempty"`
	Names     map[string]string `json:"names,omitempty"`
}

type pendingEvent struct {
	event Event
	end   int64
}

// Recorder последовательно пишет сообщения одного чата в Honcho.
type Recorder struct {
	cfg    RecorderConfig
	client api
	spool  string
	state  string

	mu       sync.Mutex
	file     *os.File
	stateMu  sync.Mutex
	current  State
	sent     map[int]bool
	recover  bool
	wake     chan struct{}
	stop     chan struct{}
	done     chan struct{}
	started  bool
	nextTry  time.Time
	failures int
}

type api interface {
	EnsureSession(ctx context.Context, sessionID string, peers map[string]PeerConfig) error
	AddPeers(ctx context.Context, sessionID string, peers map[string]PeerConfig) error
	CreateMessages(ctx context.Context, sessionID string, messages []Message) ([]Message, error)
	FindMessages(ctx context.Context, sessionID string, filters map[string]any) ([]Message, error)
	UpdatePeer(ctx context.Context, peerID string, metadata map[string]any) error
}

const (
	spoolName      = "spool.jsonl"
	stateName      = "state.json"
	maxDrainBytes  = 4 << 20
	maxBatchEvents = 100
)

// NewRecorder открывает spool и состояние, доводит хвост до целой строки.
func NewRecorder(cfg RecorderConfig, client api) (*Recorder, error) {
	if client == nil {
		return nil, errors.New("honcho: nil client")
	}
	if cfg.SessionGap <= 0 {
		cfg.SessionGap = 6 * time.Hour
	}
	if cfg.BotPeer == "" {
		cfg.BotPeer = "bot"
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("honcho: каталог %s: %w", cfg.Dir, err)
	}

	r := &Recorder{
		cfg:    cfg,
		client: client,
		spool:  filepath.Join(cfg.Dir, spoolName),
		state:  filepath.Join(cfg.Dir, stateName),
		sent:   make(map[int]bool),
		wake:   make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}

	if err := r.loadState(); err != nil {
		return nil, err
	}
	if err := r.compact(); err != nil {
		return nil, err
	}

	file, err := os.OpenFile(r.spool, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("honcho: spool: %w", err)
	}
	r.file = file
	r.dropPartialLine()

	if r.current.Offset > 0 {
		r.recover = true
	}
	return r, nil
}

// Start запускает фоновый воркер.
func (r *Recorder) Start() {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return
	}
	r.started = true
	r.mu.Unlock()
	go r.loop()
}

// Close останавливает воркер и закрывает spool.
func (r *Recorder) Close() {
	r.mu.Lock()
	started := r.started
	if started {
		select {
		case <-r.stop:
		default:
			close(r.stop)
		}
	}
	r.mu.Unlock()
	if started {
		<-r.done
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file != nil {
		_ = r.file.Close()
		r.file = nil
	}
}

// Enqueue пишет событие в spool и будит воркер.
func (r *Recorder) Enqueue(ev Event) {
	if strings.TrimSpace(ev.Text) == "" || ev.PeerID == "" {
		return
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now()
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		r.logf("honcho: marshal события: %v", err)
		return
	}
	raw = append(raw, '\n')

	r.mu.Lock()
	if r.file == nil {
		r.mu.Unlock()
		return
	}
	_, err = r.file.Write(raw)
	if err == nil {
		err = r.file.Sync()
	}
	r.mu.Unlock()
	if err != nil {
		r.logf("honcho: запись в spool: %v", err)
		return
	}

	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// MarkSent запоминает id сообщения бота, чтобы правка не создала дубль.
func (r *Recorder) MarkSent(messageID int) {
	if messageID == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sent) > 4000 {
		// Точность нужна только для недавних правок; старые id не жалко.
		r.sent = make(map[int]bool)
	}
	r.sent[messageID] = true
}

// WasSent сообщает, было ли сообщение бота уже записано в spool.
func (r *Recorder) WasSent(messageID int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sent[messageID]
}

func (r *Recorder) logf(format string, args ...any) {
	if r.cfg.Logger != nil {
		r.cfg.Logger.Printf(format, args...)
	}
}

func (r *Recorder) loop() {
	defer close(r.done)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.stop:
			return
		case <-r.wake:
		case <-ticker.C:
		}

		if time.Now().Before(r.nextTry) {
			continue
		}
		if err := r.drain(); err != nil {
			r.failures++
			delay := backoff(r.failures)
			r.nextTry = time.Now().Add(delay)
			if r.failures == 1 || r.failures%10 == 0 {
				r.logf("honcho: %s: %v (повтор через %s)", r.cfg.Workspace, err, delay)
			}
			continue
		}
		r.failures = 0
		r.nextTry = time.Time{}
	}
}

func backoff(failures int) time.Duration {
	delay := time.Second
	for i := 1; i < failures && delay < time.Minute; i++ {
		delay *= 2
	}
	if delay > time.Minute {
		delay = time.Minute
	}
	return delay
}

func (r *Recorder) drain() error {
	pending, err := r.pending()
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}

	if r.recover {
		pending, err = r.skipExisting(pending)
		if err != nil {
			return err
		}
		r.recover = false
	}

	for _, pe := range pending {
		if err := r.process(pe.event); err != nil {
			return err
		}
		r.stateMu.Lock()
		r.current.Offset = pe.end
		if err := r.saveStateLocked(); err != nil {
			r.stateMu.Unlock()
			return err
		}
		r.stateMu.Unlock()
	}
	return nil
}

func (r *Recorder) process(ev Event) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sessionID, fresh := r.sessionFor(ev)
	if fresh {
		if err := r.client.EnsureSession(ctx, sessionID, sessionPeers(ev.PeerID, r.cfg.BotPeer)); err != nil {
			return err
		}
	} else if !r.hasPeer(ev.PeerID) {
		if err := r.client.AddPeers(ctx, sessionID, map[string]PeerConfig{
			ev.PeerID: peerConfig(ev.PeerID, r.cfg.BotPeer),
		}); err != nil {
			return err
		}
	}

	if err := r.rememberName(ctx, ev); err != nil {
		// Метаданные не критичны: сообщение важнее.
		r.logf("honcho: метаданные peer %s: %v", ev.PeerID, err)
	}

	if _, err := r.client.CreateMessages(ctx, sessionID, []Message{messageFor(ev)}); err != nil {
		return err
	}

	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.current.SessionID = sessionID
	r.current.LastAt = ev.CreatedAt
	if !contains(r.current.Peers, ev.PeerID) {
		r.current.Peers = append(r.current.Peers, ev.PeerID)
	}
	if r.cfg.BotPeer != "" && !contains(r.current.Peers, r.cfg.BotPeer) {
		r.current.Peers = append(r.current.Peers, r.cfg.BotPeer)
	}
	return nil
}

func (r *Recorder) sessionFor(ev Event) (string, bool) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()

	if r.current.SessionID != "" && ev.CreatedAt.Sub(r.current.LastAt) < r.cfg.SessionGap {
		return r.current.SessionID, false
	}
	return sessionID(r.cfg.ChatID, ev.CreatedAt), true
}

func (r *Recorder) hasPeer(peerID string) bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return contains(r.current.Peers, peerID)
}

func (r *Recorder) rememberName(ctx context.Context, ev Event) error {
	if ev.PeerID == r.cfg.BotPeer || (ev.Name == "" && ev.Username == "") {
		return nil
	}
	signature := ev.Name + "|" + ev.Username

	r.stateMu.Lock()
	if r.current.Names == nil {
		r.current.Names = make(map[string]string)
	}
	if r.current.Names[ev.PeerID] == signature {
		r.stateMu.Unlock()
		return nil
	}
	r.stateMu.Unlock()

	metadata := map[string]any{"name": ev.Name, "username": ev.Username}
	if err := r.client.UpdatePeer(ctx, ev.PeerID, metadata); err != nil {
		return err
	}

	r.stateMu.Lock()
	r.current.Names[ev.PeerID] = signature
	err := r.saveStateLocked()
	r.stateMu.Unlock()
	return err
}

func (r *Recorder) pending() ([]pendingEvent, error) {
	info, err := os.Stat(r.spool)
	if err != nil {
		return nil, err
	}
	r.stateMu.Lock()
	offset := r.current.Offset
	r.stateMu.Unlock()
	if offset >= info.Size() {
		return nil, nil
	}

	file, err := os.Open(r.spool)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	limit := info.Size() - offset
	if limit > maxDrainBytes {
		limit = maxDrainBytes
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return nil, err
	}

	var out []pendingEvent
	pos := offset
	for len(raw) > 0 {
		index := bytes.IndexByte(raw, '\n')
		if index < 0 {
			break // хвост без перевода строки: сообщение ещё пишется или оборвано
		}
		line := raw[:index]
		raw = raw[index+1:]
		pos += int64(index + 1)
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			r.logf("honcho: битая строка spool, пропускаю: %v", err)
			continue
		}
		out = append(out, pendingEvent{event: ev, end: pos})
	}
	return out, nil
}

func (r *Recorder) skipExisting(pending []pendingEvent) ([]pendingEvent, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	out := make([]pendingEvent, 0, len(pending))
	for i, pe := range pending {
		if i >= maxBatchEvents {
			out = append(out, pending[i:]...)
			break
		}
		sessionID, fresh := r.sessionFor(pe.event)
		if fresh {
			out = append(out, pending[i:]...)
			break
		}
		filter := map[string]any{
			"tg_chat_id":    pe.event.ChatID,
			"tg_message_id": pe.event.MessageID,
		}
		if !pe.event.EditDate.IsZero() {
			filter["edit_date"] = editStamp(pe.event.EditDate)
		}
		found, err := r.client.FindMessages(ctx, sessionID, map[string]any{"metadata": filter})
		if err != nil {
			return nil, err
		}
		if len(found) > 0 {
			r.stateMu.Lock()
			r.current.Offset = pe.end
			_ = r.saveStateLocked()
			r.stateMu.Unlock()
			continue
		}
		out = append(out, pe)
	}
	return out, nil
}

func (r *Recorder) loadState() error {
	raw, err := os.ReadFile(r.state)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("honcho: состояние: %w", err)
	}
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, &r.current); err != nil {
		return fmt.Errorf("honcho: разбор состояния: %w", err)
	}
	return nil
}

func (r *Recorder) saveStateLocked() error {
	raw, err := json.Marshal(r.current)
	if err != nil {
		return err
	}
	tmp := r.state + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.state)
}

// dropPartialLine обрезает spool до последней целой строки.
func (r *Recorder) dropPartialLine() {
	info, err := r.file.Stat()
	if err != nil || info.Size() == 0 {
		return
	}
	file, err := os.Open(r.spool)
	if err != nil {
		return
	}
	defer file.Close()

	buf := make([]byte, 1)
	if _, err := file.Seek(-1, io.SeekEnd); err != nil {
		return
	}
	if _, err := file.Read(buf); err != nil {
		return
	}
	if buf[0] == '\n' {
		return
	}

	// Ищем последний перевод строки, оставляя всё до него.
	reader, err := os.Open(r.spool)
	if err != nil {
		return
	}
	defer reader.Close()
	raw, err := io.ReadAll(reader)
	if err != nil {
		return
	}
	index := bytes.LastIndexByte(raw, '\n')
	if index < 0 {
		_ = os.Truncate(r.spool, 0)
		return
	}
	_ = os.Truncate(r.spool, int64(index+1))

	r.stateMu.Lock()
	if r.current.Offset > int64(index+1) {
		r.current.Offset = int64(index + 1)
		_ = r.saveStateLocked()
	}
	r.stateMu.Unlock()
}

// compact переписывает spool без уже обработанных строк, если он разросся.
func (r *Recorder) compact() error {
	info, err := os.Stat(r.spool)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	r.stateMu.Lock()
	offset := r.current.Offset
	r.stateMu.Unlock()
	if offset < 8<<20 || offset >= info.Size() {
		return nil
	}

	raw, err := os.ReadFile(r.spool)
	if err != nil {
		return err
	}
	rest := raw[offset:]
	tmp := r.spool + ".tmp"
	if err := os.WriteFile(tmp, rest, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, r.spool); err != nil {
		return err
	}

	r.stateMu.Lock()
	r.current.Offset = 0
	err = r.saveStateLocked()
	r.stateMu.Unlock()
	return err
}

func sessionID(chatID int64, at time.Time) string {
	return fmt.Sprintf("tg_%d_%s", chatID, at.UTC().Format("20060102T150405Z"))
}

func peerConfig(peerID, botPeer string) PeerConfig {
	if peerID == botPeer {
		return PeerConfig{ObserveMe: false, ObserveOthers: true}
	}
	return PeerConfig{ObserveMe: true, ObserveOthers: false}
}

func sessionPeers(author, botPeer string) map[string]PeerConfig {
	peers := map[string]PeerConfig{
		botPeer: peerConfig(botPeer, botPeer),
	}
	if author != botPeer {
		peers[author] = peerConfig(author, botPeer)
	}
	return peers
}

func messageFor(ev Event) Message {
	metadata := map[string]any{
		"tg_chat_id":    ev.ChatID,
		"tg_message_id": ev.MessageID,
		"source":        "superhikkabot",
		"kind":          ev.Kind,
	}
	if ev.Name != "" {
		metadata["name"] = ev.Name
	}
	if ev.Username != "" {
		metadata["username"] = ev.Username
	}
	if ev.ReplyTo != 0 {
		metadata["reply_to"] = ev.ReplyTo
	}
	if ev.ThreadID != 0 {
		metadata["thread_id"] = ev.ThreadID
	}
	if ev.MediaType != "" {
		metadata["media_type"] = ev.MediaType
	}
	if len(ev.Forward) > 0 {
		metadata["forward_from"] = ev.Forward
	}
	if !ev.EditDate.IsZero() {
		metadata["edited"] = true
		metadata["edit_date"] = editStamp(ev.EditDate)
	}
	return Message{
		PeerID:    ev.PeerID,
		Content:   ev.Text,
		CreatedAt: ev.CreatedAt.UTC().Format(time.RFC3339Nano),
		Metadata:  metadata,
	}
}

// editStamp — стабильная строка времени правки: по ней же дедуп отличает
// исправление от исходного сообщения с тем же tg_message_id.
func editStamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
