// Package tg — тонкая обвязка над Bot API: чанки, HTML-фолбэк, хуки на отправленное.
package tg

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	chunkLimit        = 3800
	maxDownloadBytes  = 20 << 20
	maxAlbumPhotos    = 10
	maxCarouselPhotos = 50
	parseErrorSnippet = "can't parse entities"
	pollTimeout       = time.Minute
	sendTimeout       = 5 * time.Minute
	downloadTimeout   = 2 * time.Minute
	// Telegram гасит индикатор набора через 5 секунд, поэтому обновляем его чаще.
	typingInterval = 4 * time.Second
)

var (
	htmlTags = regexp.MustCompile(`<[^>]*>`)
	// Telegram склеивает соседние инлайн-код-фрагменты в одну строку, из-за чего
	// псевдовызов инструмента читается как web_searchquerysite:... .
	adjacentCode = regexp.MustCompile(`</code>(<code>)`)
)

// separateAdjacentCode раздвигает слипшиеся <code>-фрагменты пробелом.
func separateAdjacentCode(text string) string {
	return adjacentCode.ReplaceAllString(text, "</code> $1")
}

// Options — параметры клиента.
type Options struct {
	Token           string
	Transport       http.RoundTripper
	Logger          *log.Logger
	OnMessage       func(context.Context, *models.Message)
	OnEditedMessage func(context.Context, *models.Message)
}

// Client отправляет сообщения и знает, что именно он отправил.
type Client struct {
	api        *bot.Bot
	httpClient *http.Client
	username   string
	id         int64
	logger     *log.Logger

	mu       sync.RWMutex
	onSent   func(chatID int64, ids []int, text string, replyTo int)
	onEdited func(chatID int64, messageID int, text string)
}

// New авторизуется, запоминает username бота и вешает обработчик сообщений.
func New(ctx context.Context, opts Options) (*Client, error) {
	options := []bot.Option{
		bot.WithErrorsHandler(func(err error) {
			opts.Logger.Printf("telegram: %v", err)
		}),
		bot.WithDefaultHandler(func(ctx context.Context, _ *bot.Bot, update *models.Update) {
			if update == nil {
				return
			}
			if update.Message != nil && opts.OnMessage != nil {
				opts.OnMessage(ctx, update.Message)
				return
			}
			if update.EditedMessage != nil && opts.OnEditedMessage != nil {
				opts.OnEditedMessage(ctx, update.EditedMessage)
			}
		}),
	}
	baseTransport := opts.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}
	// Поллинг ограничен минутой, а отправка медиа может идти минутами при
	// медленном канале: http.Client.Timeout общий на все запросы, поэтому
	// дедлайн задаём через транспорт по пути запроса.
	options = append(options, bot.WithHTTPClient(pollTimeout, &http.Client{
		Transport: &deadlineTransport{base: baseTransport, poll: pollTimeout, send: sendTimeout},
	}))

	api, err := bot.New(opts.Token, options...)
	if err != nil {
		return nil, fmt.Errorf("telegram: %w", err)
	}

	me, err := api.GetMe(ctx)
	if err != nil {
		return nil, fmt.Errorf("telegram getMe: %w", err)
	}

	return &Client{
		api:        api,
		httpClient: &http.Client{Transport: opts.Transport, Timeout: downloadTimeout},
		username:   me.Username,
		id:         me.ID,
		logger:     opts.Logger,
	}, nil
}

// deadlineTransport ставит дедлайн на каждый HTTP-запрос: getUpdates живёт
// минуту (как и long-poll), остальные вызовы Bot API (включая sendVideo,
// editMessageMedia, sendRichMessage) — до пяти минут на медленном канале.
type deadlineTransport struct {
	base       http.RoundTripper
	poll, send time.Duration
}

func (t *deadlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	timeout := t.send
	if strings.HasSuffix(req.URL.Path, "/getUpdates") {
		timeout = t.poll
	}
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelReadCloser{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// Username возвращает username без @.
func (c *Client) Username() string { return c.username }

// ID возвращает id бота.
func (c *Client) ID() int64 { return c.id }

// API отдаёт клиент Bot API: он нужен там, где нужны методы, которых нет в обвязке.
func (c *Client) API() *bot.Bot { return c.api }

// SetHooks задаёт обработчики отправленных и отредактированных сообщений.
func (c *Client) SetHooks(onSent func(chatID int64, ids []int, text string, replyTo int), onEdited func(chatID int64, messageID int, text string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onSent = onSent
	c.onEdited = onEdited
}

func (c *Client) sent(chatID int64, ids []int, text string, replyTo int) {
	c.mu.RLock()
	hook := c.onSent
	c.mu.RUnlock()
	if hook != nil {
		hook(chatID, ids, text, replyTo)
	}
}

func (c *Client) edited(chatID int64, messageID int, text string) {
	c.mu.RLock()
	hook := c.onEdited
	c.mu.RUnlock()
	if hook != nil {
		hook(chatID, messageID, text)
	}
}

// Send отправляет текст чанками и возвращает id отправленных сообщений.
func (c *Client) Send(ctx context.Context, chatID int64, replyTo int, text string) ([]int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}

	var ids []int
	for i, chunk := range split(text) {
		reply := 0
		if i == 0 {
			reply = replyTo
		}

		msg, err := c.sendChunk(ctx, chatID, reply, chunk)
		if err != nil {
			return ids, err
		}
		ids = append(ids, msg.ID)
	}

	c.sent(chatID, ids, text, replyTo)
	return ids, nil
}

func (c *Client) sendChunk(ctx context.Context, chatID int64, replyTo int, chunk string) (*models.Message, error) {
	chunk = separateAdjacentCode(chunk)
	params := &bot.SendMessageParams{
		ChatID:    chatID,
		Text:      chunk,
		ParseMode: models.ParseModeHTML,
		LinkPreviewOptions: &models.LinkPreviewOptions{
			IsDisabled: bot.True(),
		},
	}
	if replyTo > 0 {
		params.ReplyParameters = &models.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
	}

	msg, err := c.api.SendMessage(ctx, params)
	if err == nil {
		return msg, nil
	}
	if !strings.Contains(err.Error(), parseErrorSnippet) {
		return nil, err
	}

	params.Text = stripHTML(chunk)
	params.ParseMode = ""
	return c.api.SendMessage(ctx, params)
}

// Edit меняет текст сообщения, откатываясь на plain text при разметке-ошибке.
func (c *Client) Edit(ctx context.Context, chatID int64, messageID int, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if len([]rune(text)) > chunkLimit {
		text = string([]rune(text)[:chunkLimit])
	}
	text = separateAdjacentCode(text)

	params := &bot.EditMessageTextParams{
		ChatID:             chatID,
		MessageID:          messageID,
		Text:               text,
		ParseMode:          models.ParseModeHTML,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: bot.True()},
	}

	_, err := c.api.EditMessageText(ctx, params)
	if err != nil && strings.Contains(err.Error(), parseErrorSnippet) {
		params.Text = stripHTML(text)
		params.ParseMode = ""
		_, err = c.api.EditMessageText(ctx, params)
	}
	if err != nil {
		return err
	}

	c.edited(chatID, messageID, text)
	return nil
}

// Replace переписывает сообщение целиком: первый чанк уходит правкой,
// остальные — новыми сообщениями. Возвращает id всех частей.
func (c *Client) Replace(ctx context.Context, chatID int64, messageID int, text string) ([]int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}

	chunks := split(text)
	if err := c.Edit(ctx, chatID, messageID, chunks[0]); err != nil {
		return nil, err
	}

	ids := []int{messageID}
	var tail []int
	for _, chunk := range chunks[1:] {
		msg, err := c.sendChunk(ctx, chatID, 0, chunk)
		if err != nil {
			return ids, err
		}
		tail = append(tail, msg.ID)
	}
	ids = append(ids, tail...)

	if len(tail) > 0 {
		c.sent(chatID, tail, strings.Join(chunks[1:], "\n"), 0)
	}
	return ids, nil
}

// Delete удаляет сообщение. Ошибка не фатальна для вызывающего.
func (c *Client) Delete(ctx context.Context, chatID int64, messageID int) error {
	_, err := c.api.DeleteMessage(ctx, &bot.DeleteMessageParams{ChatID: chatID, MessageID: messageID})
	return err
}

// Typing показывает индикатор набора и продлевает его, пока не вызван stop.
// Возвращённую функцию нужно вызвать, когда ответ готов или обработчик завершился.
func (c *Client) Typing(ctx context.Context, chatID int64) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)

	send := func() {
		_, _ = c.api.SendChatAction(ctx, &bot.SendChatActionParams{ChatID: chatID, Action: models.ChatActionTyping})
	}
	send()

	go func() {
		ticker := time.NewTicker(typingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				send()
			}
		}
	}()

	return cancel
}

// Download скачивает файл по file_id в память.
func (c *Client) Download(ctx context.Context, fileID string) ([]byte, error) {
	file, err := c.api.GetFile(ctx, &bot.GetFileParams{FileID: fileID})
	if err != nil {
		return nil, fmt.Errorf("getFile: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.api.FileDownloadLink(file), nil)
	if err != nil {
		return nil, fmt.Errorf("download request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("file download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("file download: HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes))
	if err != nil {
		return nil, fmt.Errorf("reading file: %w", err)
	}
	return data, nil
}

// SendVideo отправляет видео файлом; подпись не нужна.
func (c *Client) SendVideo(ctx context.Context, chatID int64, replyTo int, path string, width, height, duration int) (int, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("opening video: %w", err)
	}
	defer file.Close()

	params := &bot.SendVideoParams{
		ChatID:            chatID,
		Video:             &models.InputFileUpload{Filename: filepath.Base(path), Data: file},
		Width:             width,
		Height:            height,
		Duration:          duration,
		SupportsStreaming: true,
	}
	if replyTo > 0 {
		params.ReplyParameters = &models.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
	}

	msg, err := c.api.SendVideo(ctx, params)
	if err != nil {
		return 0, err
	}

	c.sent(chatID, []int{msg.ID}, "[video]", replyTo)
	return msg.ID, nil
}

// EditVideo заменяет текст или медиа сообщения скачанным видео: плейсхолдер
// «Downloading…» превращается в само видео, новых сообщений не появляется.
func (c *Client) EditVideo(ctx context.Context, chatID int64, messageID int, path string, width, height, duration int) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("opening video: %w", err)
	}
	defer file.Close()

	params := &bot.EditMessageMediaParams{
		ChatID:    chatID,
		MessageID: messageID,
		Media: &models.InputMediaVideo{
			Media:             "attach://video" + filepath.Ext(path),
			MediaAttachment:   file,
			Width:             width,
			Height:            height,
			Duration:          duration,
			SupportsStreaming: true,
		},
	}

	if _, err := c.api.EditMessageMedia(ctx, params); err != nil {
		return err
	}

	c.edited(chatID, messageID, "[video]")
	return nil
}

// EditPhoto заменяет текст или медиа сообщения одной картинкой.
func (c *Client) EditPhoto(ctx context.Context, chatID int64, messageID int, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("opening photo: %w", err)
	}
	defer file.Close()

	params := &bot.EditMessageMediaParams{
		ChatID:    chatID,
		MessageID: messageID,
		Media: &models.InputMediaPhoto{
			Media:           "attach://photo" + filepath.Ext(path),
			MediaAttachment: file,
		},
	}

	if _, err := c.api.EditMessageMedia(ctx, params); err != nil {
		return err
	}

	c.edited(chatID, messageID, "[photo]")
	return nil
}

// SendPhotos отправляет фото альбомами до 10 штук и возвращает все id.
func (c *Client) SendPhotos(ctx context.Context, chatID int64, replyTo int, paths []string) ([]int, error) {
	var ids []int

	for start := 0; start < len(paths); start += maxAlbumPhotos {
		end := min(start+maxAlbumPhotos, len(paths))
		batch := paths[start:end]

		// Альбом Telegram принимает только от 2 фото: одну картинку шлём отдельно.
		if len(batch) == 1 {
			id, err := c.sendSinglePhoto(ctx, chatID, replyTo, batch[0])
			if err != nil {
				return ids, err
			}
			ids = append(ids, id)
			continue
		}

		media, files, err := photoBatch(batch)
		if err != nil {
			return ids, err
		}

		params := &bot.SendMediaGroupParams{ChatID: chatID, Media: media}
		if replyTo > 0 && len(ids) == 0 {
			params.ReplyParameters = &models.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
		}

		messages, err := c.api.SendMediaGroup(ctx, params)
		closeFiles(files)
		if err != nil {
			return ids, err
		}

		for _, msg := range messages {
			ids = append(ids, msg.ID)
		}
	}

	c.sent(chatID, ids, "[photo]", replyTo)
	return ids, nil
}

// SendPhotoCarousel отправляет фотопост одним rich-сообщением: каруселью
// (slideshow), а не набором отдельных картинок-альбомов.
func (c *Client) SendPhotoCarousel(ctx context.Context, chatID int64, replyTo int, paths []string) ([]int, error) {
	var ids []int

	for start := 0; start < len(paths); start += maxCarouselPhotos {
		end := min(start+maxCarouselPhotos, len(paths))

		reply := 0
		if len(ids) == 0 {
			reply = replyTo
		}

		id, err := c.sendPhotoCarousel(ctx, chatID, reply, paths[start:end])
		if err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}

	c.sent(chatID, ids, "[photo]", replyTo)
	return ids, nil
}

func (c *Client) sendPhotoCarousel(ctx context.Context, chatID int64, replyTo int, paths []string) (int, error) {
	blocks, files, err := slideshowBlocks(paths)
	if err != nil {
		return 0, err
	}
	defer closeFiles(files)

	params := &bot.SendRichMessageParams{
		ChatID: chatID,
		RichMessage: models.InputRichMessage{
			Blocks: []models.InputRichBlock{{
				Type:                    models.RichBlockTypeSlideshow,
				InputRichBlockSlideshow: &models.InputRichBlockSlideshow{Blocks: blocks},
			}},
		},
	}
	if replyTo > 0 {
		params.ReplyParameters = &models.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
	}

	msg, err := c.api.SendRichMessage(ctx, params)
	if err != nil {
		return 0, err
	}
	return msg.ID, nil
}

func (c *Client) sendSinglePhoto(ctx context.Context, chatID int64, replyTo int, path string) (int, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("opening photo: %w", err)
	}
	defer file.Close()

	params := &bot.SendPhotoParams{
		ChatID: chatID,
		Photo:  &models.InputFileUpload{Filename: filepath.Base(path), Data: file},
	}
	if replyTo > 0 {
		params.ReplyParameters = &models.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
	}

	msg, err := c.api.SendPhoto(ctx, params)
	if err != nil {
		return 0, err
	}
	return msg.ID, nil
}

// photoBatch открывает файлы и собирает элементы альбома.
func photoBatch(paths []string) ([]models.InputMedia, []*os.File, error) {
	media := make([]models.InputMedia, 0, len(paths))
	files := make([]*os.File, 0, len(paths))

	for i, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			closeFiles(files)
			return nil, nil, fmt.Errorf("opening photo %s: %w", path, err)
		}
		files = append(files, file)

		media = append(media, &models.InputMediaPhoto{
			Media:           fmt.Sprintf("attach://photo%d", i),
			MediaAttachment: file,
		})
	}

	return media, files, nil
}

// slideshowBlocks открывает файлы и собирает блоки карусели.
func slideshowBlocks(paths []string) ([]models.InputRichBlock, []*os.File, error) {
	blocks := make([]models.InputRichBlock, 0, len(paths))
	files := make([]*os.File, 0, len(paths))

	for i, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			closeFiles(files)
			return nil, nil, fmt.Errorf("opening photo %s: %w", path, err)
		}
		files = append(files, file)

		photo := &models.InputRichBlockPhoto{
			Photo: models.InputMediaPhoto{
				Media:           fmt.Sprintf("attach://photo%d", i),
				MediaAttachment: file,
			},
		}
		blocks = append(blocks, models.InputRichBlock{
			Type:                models.RichBlockTypePhoto,
			InputRichBlockPhoto: photo,
		})
	}

	return blocks, files, nil
}

func closeFiles(files []*os.File) {
	for _, file := range files {
		_ = file.Close()
	}
}

// stripHTML убирает теги: запасной путь, когда Telegram не принял разметку.
func stripHTML(text string) string {
	return strings.TrimSpace(htmlTags.ReplaceAllString(text, ""))
}

// split режет текст на куски по абзацам, не разрывая слова.
func split(text string) []string {
	runes := []rune(text)
	if len(runes) <= chunkLimit {
		return []string{text}
	}

	var chunks []string
	var current strings.Builder

	flush := func() {
		if chunk := strings.TrimSpace(current.String()); chunk != "" {
			chunks = append(chunks, chunk)
		}
		current.Reset()
	}

	for _, paragraph := range strings.Split(text, "\n") {
		line := []rune(paragraph)
		if len(line) > chunkLimit {
			flush()
			for len(line) > chunkLimit {
				chunks = append(chunks, string(line[:chunkLimit]))
				line = line[chunkLimit:]
			}
			current.WriteString(string(line))
			current.WriteString("\n")
			continue
		}

		if current.Len() > 0 && len([]rune(current.String()))+len(line)+1 > chunkLimit {
			flush()
		}
		current.WriteString(paragraph)
		current.WriteString("\n")
	}
	flush()

	if len(chunks) == 0 {
		return []string{text}
	}
	return chunks
}

// Escape экранирует символы, которые Telegram считает разметкой.
func Escape(text string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return replacer.Replace(text)
}
