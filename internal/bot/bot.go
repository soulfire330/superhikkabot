// Package bot — роутер и обработчики сообщений.
package bot

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"

	"github.com/soulfire330/superhikkabot/internal/config"
	"github.com/soulfire330/superhikkabot/internal/dialog"
	"github.com/soulfire330/superhikkabot/internal/digest"
	"github.com/soulfire330/superhikkabot/internal/harness"
	"github.com/soulfire330/superhikkabot/internal/honcho"
	"github.com/soulfire330/superhikkabot/internal/llm"
	"github.com/soulfire330/superhikkabot/internal/media"
	"github.com/soulfire330/superhikkabot/internal/pdftext"
	"github.com/soulfire330/superhikkabot/internal/photo"
	"github.com/soulfire330/superhikkabot/internal/tg"
	"github.com/soulfire330/superhikkabot/internal/video"
)

var linkPattern = regexp.MustCompile(`https?://[^\s<>"']+`)

// linkFilterPattern ловит и голые www.-ссылки: их не пишем в долговременную память.
var linkFilterPattern = regexp.MustCompile(`(?i)(https?://|www\.)[^\s<>"']+`)

// mentionPattern — запасной разбор @username, если Telegram не прислал entity.
var mentionPattern = regexp.MustCompile(`@[A-Za-z0-9_]{3,}`)

// Deps — всё, что нужно роутеру.
type Deps struct {
	TG      *tg.Client
	Config  *config.Config
	LLM     *llm.Client
	Digest  *digest.Client
	Media   *media.Service
	Video   *video.Service
	Photo   *photo.Service
	Dialog  *dialog.Store
	Harness *harness.Runner
	Memory  *honcho.Memory
	Logger  *log.Logger
}

// Bot маршрутизирует сообщения по командам.
type Bot struct {
	deps Deps

	// Альбом приходит отдельным сообщением на каждое фото: на один альбом
	// отвечаем один раз, остальные апдейты группы пропускаем.
	albumMu  sync.Mutex
	answered map[string]time.Time

	// ignored хранит чаты, которым бот уже сказал "молчу" в лог: один раз на чат.
	ignored sync.Map
}

// New собирает роутер.
func New(deps Deps) *Bot {
	return &Bot{deps: deps, answered: make(map[string]time.Time)}
}

// Handle разбирает одно сообщение.
func (b *Bot) Handle(ctx context.Context, msg *models.Message) {
	if msg == nil || msg.From == nil || msg.From.IsBot {
		return
	}
	if !b.allowed(msg) {
		return
	}

	// Фото запоминаем всегда: по нему потом можно задать вопрос реплаем.
	if b.deps.Photo != nil {
		b.deps.Photo.Observe(msg)
	}

	raw := messageText(msg)
	text := raw

	mentioned := false
	if text != "" {
		text, mentioned = stripMention(text, b.deps.TG.Username())
	}

	// "+" в начале реплая на бота — знак "молчи": пост не отвечаем и в контекст не берём.
	if silentReply(msg, text, b.deps.Dialog, b.deps.TG.Username()) {
		if b.deps.Logger != nil {
			b.deps.Logger.Printf("игнорирую реплай с «+»: chat=%d from=%d", msg.Chat.ID, msg.From.ID)
		}
		return
	}

	b.deps.Dialog.Record(msg.Chat.ID, msg.ID, replyID(msg), text, userLabel(msg.From), false)
	b.observeMemory(msg, raw)

	if strings.HasPrefix(text, "/start") {
		b.start(ctx, msg)
		return
	}

	command, argument := splitCommand(text)
	if b.deps.Logger != nil {
		b.deps.Logger.Printf("сообщение: chat=%d from=%d command=%q len=%d", msg.Chat.ID, msg.From.ID, command, len(text))
	}
	switch command {
	case "dev":
		b.dev(ctx, msg, argument)
		return
	case "deploy":
		b.manualDeploy(ctx, msg)
		return
	case "tldr":
		b.digest(ctx, msg, argument)
		return
	case "open", "ask", "бро":
		if strings.TrimSpace(argument) == "" && messageText(msg.ReplyToMessage) == "" {
			b.send(ctx, msg, "Ask a question: <code>open what's new in Go 1.27</code>")
			return
		}
		// Стилизация hikka включается только по прямому обращению «бро».
		// open/ask получают системный промт только с правилами работы с памятью.
		if command == "бро" {
			ctx = llm.WithHikkaStyle(ctx)
		}
		// Без аргумента, но с реплаем — отвечаем на сообщение, на которое ответили.
		b.answer(ctx, msg, argument)
		return
	}

	// Согласие отправляем до остальной маршрутизации: оно должно приходить и на
	// реплаи (в том числе на ответ агента), а не только на одиночные сообщения.
	// Команды обработаны выше и репликой согласия не сопровождаются.
	agreed := b.agree(ctx, msg)

	// Реплай на сообщение агента продолжает ту самую сессию, а не общую болталку.
	if b.continueSession(ctx, msg, text) {
		return
	}

	private := isPrivate(msg)

	if link := firstLink(text); link != "" {
		if media.Supported(link) {
			b.mediaLink(ctx, msg, link)
			return
		}
		if mentioned || private {
			b.linkHint(ctx, msg, link)
			return
		}
	}

	if b.deps.Photo != nil && photo.Supported(msg) && text == "" {
		if mentioned || private {
			if !b.firstOfAlbum(msg) {
				return
			}
			b.describePhoto(ctx, msg)
		}
		return
	}

	if text == "" {
		return
	}

	// Ссылки и медиа уже обработаны; на обычный текст отмеченному человеку
	// второго ответа не шлём — ему уже ушла реплика согласия.
	if agreed {
		return
	}

	if isReplyToBot(msg, b.deps.Dialog, b.deps.TG.Username()) || mentioned || private {
		b.answer(ctx, msg, text)
	}
}

// agreementPhrases — реплики, которыми бот подтверждает чужие сообщения.
var agreementPhrases = []string{"+++", "согласен", "поддерживаю", "с языка снял", "этот прав"}

// agree отвечает случайной репликой согласия, если автор сообщения в agree_users.
func (b *Bot) agree(ctx context.Context, msg *models.Message) bool {
	if b.deps.Config == nil || !b.deps.Config.Agrees(msg.From.ID) {
		return false
	}
	b.send(ctx, msg, agreementPhrases[rand.IntN(len(agreementPhrases))])
	return true
}

// allowed — первая и единственная проверка доступа. Всё, что её не прошло,
// игнорируется молча, даже /start.
func (b *Bot) allowed(msg *models.Message) bool {
	if b.deps.Config.Allows(msg.Chat.ID) {
		return true
	}
	// Админу разрешена личка: его id уже в конфиге, дублировать в allowed_chats незачем.
	if isPrivate(msg) && b.deps.Config.IsAdmin(msg.From.ID) {
		return true
	}
	// Один раз на чат: без этого непонятно, какой id добавлять в allowed_chats.
	if _, seen := b.ignored.LoadOrStore(msg.Chat.ID, true); !seen && b.deps.Logger != nil {
		b.deps.Logger.Printf("игнорирую чат %d (type=%s, title=%q, from=%d)", msg.Chat.ID, msg.Chat.Type, msg.Chat.Title, msg.From.ID)
	}
	return false
}

func messageText(msg *models.Message) string {
	if msg == nil {
		return ""
	}
	if text := strings.TrimSpace(msg.Text); text != "" {
		return text
	}
	return strings.TrimSpace(msg.Caption)
}

// observeMemory ставит входящее сообщение в очередь долговременной памяти.
func (b *Bot) observeMemory(msg *models.Message, raw string) {
	if b.deps.Memory == nil || msg == nil || msg.From == nil || msg.From.IsBot {
		return
	}
	minWords := 0
	if b.deps.Config != nil {
		minWords = b.deps.Config.Honcho.MinWords
	}

	created := time.Now()
	if msg.Date != 0 {
		created = time.Unix(int64(msg.Date), 0)
	}
	editDate := time.Time{}
	if msg.EditDate != 0 {
		editDate = time.Unix(int64(msg.EditDate), 0)
		created = editDate
	}

	ev := honcho.Event{
		Kind:      "human",
		ChatID:    msg.Chat.ID,
		MessageID: msg.ID,
		PeerID:    strconv.FormatInt(msg.From.ID, 10),
		Name:      userLabel(msg.From),
		Username:  msg.From.Username,
		Text:      raw,
		CreatedAt: created,
		ReplyTo:   replyID(msg),
		ThreadID:  msg.MessageThreadID,
		MediaType: mediaType(msg),
		Forward:   forwardInfo(msg.ForwardOrigin),
		EditDate:  editDate,
	}
	// Имена и username помним для всех участников, даже если сообщение не пишем.
	b.deps.Memory.Remember(ev.ChatID, ev)

	// Ссылки в долговременную память не пишем: выкидываем URL и смотрим, осталось
	// ли содержательное сообщение (по порогу min_words).
	clean := stripLinks(raw)
	if memorySkipped(msg, clean, minWords) {
		return
	}
	ev.Text = clean
	b.deps.Memory.Observe(ev)
}

// stripLinks убирает URL из текста и схлопывает пробелы.
func stripLinks(text string) string {
	cleaned := linkFilterPattern.ReplaceAllString(text, " ")
	return strings.Join(strings.Fields(cleaned), " ")
}

// memorySkipped отсеивает пересланное, посты каналов и слишком короткие
// сообщения. В контексте текущей ветки они остаются: это фильтр только для
// долговременной памяти.
func memorySkipped(msg *models.Message, text string, minWords int) bool {
	if msg == nil || strings.TrimSpace(text) == "" {
		return true
	}
	if msg.ForwardOrigin != nil || msg.IsAutomaticForward || msg.SenderChat != nil {
		return true
	}
	return minWords > 0 && wordCount(text) < minWords
}

// wordCount считает слова как последовательности букв и цифр: эмодзи и
// пунктуация словом не считаются.
func wordCount(text string) int {
	count := 0
	inWord := false
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if !inWord {
				count++
				inWord = true
			}
			continue
		}
		inWord = false
	}
	return count
}

// HandleEdit пишет правку сообщения в память отдельным сообщением-исправлением:
// content в Honcho не редактируется, а metadata.edit_date отличает её от исходника.
func (b *Bot) HandleEdit(ctx context.Context, msg *models.Message) {
	if msg == nil || msg.From == nil || msg.From.IsBot || !b.allowed(msg) {
		return
	}
	raw := messageText(msg)
	if raw == "" {
		return
	}
	if b.deps.Dialog != nil {
		b.deps.Dialog.UpdateText(msg.Chat.ID, msg.ID, raw)
	}
	b.observeMemory(msg, raw)
}

// mediaType возвращает тип вложения, если текст — подпись к медиа.
func mediaType(msg *models.Message) string {
	switch {
	case len(msg.Photo) > 0:
		return "photo"
	case msg.Video != nil:
		return "video"
	case msg.VideoNote != nil:
		return "video_note"
	case msg.Animation != nil:
		return "animation"
	case msg.Audio != nil:
		return "audio"
	case msg.Voice != nil:
		return "voice"
	case msg.Document != nil:
		return "document"
	case msg.Sticker != nil:
		return "sticker"
	case msg.Poll != nil:
		return "poll"
	case msg.Location != nil:
		return "location"
	case msg.Contact != nil:
		return "contact"
	case msg.LivePhoto != nil:
		return "live_photo"
	default:
		return ""
	}
}

// forwardInfo описывает источник пересланного сообщения для metadata.
func forwardInfo(origin *models.MessageOrigin) map[string]any {
	if origin == nil {
		return nil
	}

	info := map[string]any{"type": string(origin.Type)}
	switch origin.Type {
	case models.MessageOriginTypeUser:
		if o := origin.MessageOriginUser; o != nil {
			info["date"] = time.Unix(int64(o.Date), 0).UTC().Format(time.RFC3339)
			info["user_id"] = o.SenderUser.ID
			info["name"] = userLabel(&o.SenderUser)
			if o.SenderUser.Username != "" {
				info["username"] = o.SenderUser.Username
			}
		}
	case models.MessageOriginTypeHiddenUser:
		if o := origin.MessageOriginHiddenUser; o != nil {
			info["date"] = time.Unix(int64(o.Date), 0).UTC().Format(time.RFC3339)
			info["name"] = o.SenderUserName
		}
	case models.MessageOriginTypeChat:
		if o := origin.MessageOriginChat; o != nil {
			info["date"] = time.Unix(int64(o.Date), 0).UTC().Format(time.RFC3339)
			info["chat_id"] = o.SenderChat.ID
			info["chat_title"] = o.SenderChat.Title
			if o.AuthorSignature != nil {
				info["author_signature"] = *o.AuthorSignature
			}
		}
	case models.MessageOriginTypeChannel:
		if o := origin.MessageOriginChannel; o != nil {
			info["date"] = time.Unix(int64(o.Date), 0).UTC().Format(time.RFC3339)
			info["chat_id"] = o.Chat.ID
			info["chat_title"] = o.Chat.Title
			info["message_id"] = o.MessageID
			if o.AuthorSignature != nil {
				info["author_signature"] = *o.AuthorSignature
			}
		}
	}
	return info
}

func isPrivate(msg *models.Message) bool {
	return string(msg.Chat.Type) == "private"
}

func (b *Bot) start(ctx context.Context, msg *models.Message) {
	_, _ = b.deps.TG.Send(ctx, msg.Chat.ID, msg.ID, welcome)
}

const welcome = `Hi. I can:
• <code>open &lt;question&gt;</code> (or <code>ask</code>) — neutral answer, searching the web when needed
• <code>бро &lt;question&gt;</code> — same, but in hikka style
• <code>tldr &lt;link&gt;</code> — summarize a page, video, repository or PDF
• <code>tldr</code> as a reply to a message, PDF or <code>tldr &lt;text&gt;</code> — key points summary
• reply to a message — continue the conversation with context
• a TikTok or Instagram link — download the video or photos
• reply to a video/photo — answer based on its content
• <code>dev &lt;task&gt;</code> — call the agent (admins only)
• <code>deploy</code> — rebuild and restart the bot with current changes (admins only)

In a private chat you can write without a command.`

func (b *Bot) dev(ctx context.Context, msg *models.Message, task string) {
	if b.deps.Harness == nil || !b.deps.Config.IsAdmin(msg.From.ID) {
		return
	}
	if strings.TrimSpace(task) == "" {
		b.send(ctx, msg, "Describe the task: <code>dev add a ping command</code>")
		return
	}

	// Каждый dev — новая pi-сессия; реплай на ответ её продолжит.
	prompt := devPrompt(msg, task)
	if !b.agentRun(ctx, msg, func(progress harness.ProgressFunc) (harness.Reply, error) {
		return b.deps.Harness.RunWithProgress(ctx, msg.Chat.ID, prompt, progress)
	}) {
		return
	}

	if !b.deps.Config.Harness.Deploy {
		return
	}

	b.send(ctx, msg, "Building myself with the new changes…")
	go b.deploy(task)
}

// devPrompt добавляет к задаче текст сообщения, на которое ответили: агент
// не видит переписку Telegram, и без этого реплай терял бы весь контекст.
func devPrompt(msg *models.Message, task string) string {
	if msg == nil || msg.ReplyToMessage == nil {
		return task
	}

	quoted := messageText(msg.ReplyToMessage)
	if quoted == "" {
		return task
	}

	return "Задача:\n" + task + "\n\nСообщение, на которое ответили (его текст):\n" + quoted
}

// continueSession уводит реплай на сообщение агента в его сессию.
func (b *Bot) continueSession(ctx context.Context, msg *models.Message, text string) bool {
	if b.deps.Harness == nil || msg.ReplyToMessage == nil {
		return false
	}
	if !b.deps.Config.IsAdmin(msg.From.ID) {
		return false
	}

	prompt := strings.TrimSpace(text)
	if prompt == "" {
		return false
	}

	session, ok := b.deps.Harness.ReplySession(msg.Chat.ID, msg.ReplyToMessage.ID)
	if !ok {
		return false
	}

	if !b.agentRun(ctx, msg, func(progress harness.ProgressFunc) (harness.Reply, error) {
		return b.deps.Harness.ContinueWithProgress(ctx, msg.Chat.ID, session, prompt, progress)
	}) {
		return true
	}

	if b.deps.Config.Harness.Deploy {
		b.send(ctx, msg, "Building myself with the new changes…")
		go b.deploy(prompt)
	}
	return true
}

// agentRun показывает живой статус, гоняет агента и переписывает заглушку ответом.
// Статус обновляется по событиям pi: что агент читает, правит и запускает.
// Возвращает false, если прогон провалился.
func (b *Bot) agentRun(ctx context.Context, msg *models.Message, run func(harness.ProgressFunc) (harness.Reply, error)) bool {
	stopTyping := b.deps.TG.Typing(ctx, msg.Chat.ID)
	defer stopTyping()
	placeholder := b.sendStatus(ctx, msg, "⏳ Working…")

	status := newRunStatus(ctx, b, msg.Chat.ID, placeholder)
	reply, err := run(status.Report)
	status.Stop()
	if err != nil {
		b.replaceOrSend(ctx, msg, placeholder, "⚠️ "+tg.Escape(err.Error()))
		return false
	}

	answer := reply.Text
	if strings.TrimSpace(answer) == "" {
		answer = "Done, but the agent returned no text."
	}

	ids := b.replaceOrSend(ctx, msg, placeholder, tg.Markdown(answer))
	b.deps.Harness.RememberReply(msg.Chat.ID, ids, reply.SessionPath)
	return true
}

func (b *Bot) deploy(task string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	// При успехе Deploy заменяет процесс и не возвращается: ответ придёт уже из нового.
	result, err := b.deps.Harness.Deploy(ctx, task)
	if err != nil {
		b.deps.Logger.Printf("deploy: %v", err)
		return
	}
	b.deps.Logger.Printf("deploy: %s", result)
}

// manualDeploy — команда deploy: собрать рабочую копию и перезапуститься,
// не дожидаясь правок агента. Только для админов.
func (b *Bot) manualDeploy(ctx context.Context, msg *models.Message) {
	if b.deps.Harness == nil || !b.deps.Config.IsAdmin(msg.From.ID) {
		return
	}

	stopTyping := b.deps.TG.Typing(ctx, msg.Chat.ID)

	ids, err := b.deps.TG.Send(ctx, msg.Chat.ID, msg.ID, "Building myself with the current changes…")
	placeholder := 0
	if err != nil {
		b.deps.Logger.Printf("telegram: отправка не удалась: %v", err)
	}
	if len(ids) > 0 {
		placeholder = ids[0]
	}
	if placeholder != 0 {
		if err := harness.SaveDeployNote(harness.DeployNote{ChatID: msg.Chat.ID, MessageID: placeholder}); err != nil {
			b.deps.Logger.Printf("deploy: записка: %v", err)
		}
	}

	go func(chatID int64, messageID int) {
		defer stopTyping()
		dctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()

		result, err := b.deps.Harness.Deploy(dctx, "manual deploy")
		if err != nil {
			b.deps.Logger.Printf("deploy: %v", err)
			harness.ClearDeployNote()
			text := "⚠️ Build failed: " + tg.Escape(err.Error())
			if messageID != 0 {
				_, _ = b.deps.TG.Replace(dctx, chatID, messageID, text)
			} else {
				_, _ = b.deps.TG.Send(dctx, chatID, 0, text)
			}
			return
		}
		b.deps.Logger.Printf("deploy: %s", result)
	}(msg.Chat.ID, placeholder)
}

func (b *Bot) digest(ctx context.Context, msg *models.Message, argument string) {
	source := firstLink(argument)
	if source == "" {
		source = firstLink(msg.Text)
	}
	if source != "" {
		b.digestLink(ctx, msg, source)
		return
	}

	// PDF: сам файл или документ, на который ответили.
	if doc := pdfDocument(msg); doc != nil {
		b.digestPDF(ctx, msg, doc)
		return
	}
	if msg.ReplyToMessage != nil {
		if doc := pdfDocument(msg.ReplyToMessage); doc != nil {
			b.digestPDF(ctx, msg, doc)
			return
		}
	}

	// Ссылки нет — пересказываем текст: аргумент команды или сообщение, на которое ответили.
	text := strings.TrimSpace(argument)
	if text == "" && msg.ReplyToMessage != nil {
		text = messageText(msg.ReplyToMessage)
	}
	if text == "" {
		b.send(ctx, msg, "Give me a link or text: <code>tldr https://…</code>, <code>tldr &lt;text&gt;</code> or a reply to a message")
		return
	}

	stopTyping := b.deps.TG.Typing(ctx, msg.Chat.ID)
	defer stopTyping()

	summary, err := b.deps.Digest.TextSummary(ctx, text)
	if err != nil {
		b.send(ctx, msg, "⚠️ "+tg.Escape(err.Error()))
		return
	}

	b.send(ctx, msg, tg.LLMText(summary))
}

func (b *Bot) digestLink(ctx context.Context, msg *models.Message, source string) {
	stopTyping := b.deps.TG.Typing(ctx, msg.Chat.ID)
	defer stopTyping()

	result, err := b.deps.Digest.Summary(ctx, source)
	if err != nil {
		b.send(ctx, msg, "⚠️ "+tg.Escape(err.Error()))
		return
	}

	b.send(ctx, msg, fmt.Sprintf("<b>%s</b>\n\n%s", tg.Escape(result.Title), tg.LLMText(result.Summary)))
}

// digestPDF скачивает PDF из Telegram, достаёт текстовый слой и пересказывает.
func (b *Bot) digestPDF(ctx context.Context, msg *models.Message, doc *models.Document) {
	stopTyping := b.deps.TG.Typing(ctx, msg.Chat.ID)
	defer stopTyping()

	data, err := b.deps.TG.Download(ctx, doc.FileID)
	if err != nil {
		b.send(ctx, msg, "⚠️ "+tg.Escape(err.Error()))
		return
	}

	text, err := pdftext.Extract(data)
	if err != nil {
		b.send(ctx, msg, "⚠️ "+tg.Escape(err.Error()))
		return
	}

	name := strings.TrimSpace(doc.FileName)
	if name == "" {
		name = "document.pdf"
	}

	result, err := b.deps.Digest.DocumentSummary(ctx, name, text)
	if err != nil {
		b.send(ctx, msg, "⚠️ "+tg.Escape(err.Error()))
		return
	}

	b.send(ctx, msg, fmt.Sprintf("<b>%s</b>\n\n%s", tg.Escape(result.Title), tg.LLMText(result.Summary)))
}

// pdfDocument возвращает PDF-документ сообщения, если он есть.
func pdfDocument(msg *models.Message) *models.Document {
	if msg == nil || msg.Document == nil {
		return nil
	}
	doc := msg.Document
	if strings.EqualFold(strings.TrimSpace(doc.MimeType), "application/pdf") ||
		strings.HasSuffix(strings.ToLower(strings.TrimSpace(doc.FileName)), ".pdf") {
		return doc
	}
	return nil
}

func (b *Bot) mediaLink(ctx context.Context, msg *models.Message, link string) {
	if err := b.deps.Media.Submit(ctx, msg.Chat.ID, msg.ID, link); err != nil {
		b.deps.Logger.Printf("media: %v", err)
	}
}

// linkHint подсказывает про tldr, когда ссылка не медийная.
func (b *Bot) linkHint(ctx context.Context, msg *models.Message, link string) {
	b.send(ctx, msg, fmt.Sprintf(
		"I only download TikTok and Instagram. For content: <code>tldr %s</code>",
		tg.Escape(link),
	))
}

// firstOfAlbum сообщает, первый ли это апдейт альбома за последние секунды.
func (b *Bot) firstOfAlbum(msg *models.Message) bool {
	if msg.MediaGroupID == "" {
		return true
	}

	b.albumMu.Lock()
	defer b.albumMu.Unlock()

	now := time.Now()
	for groupID, seen := range b.answered {
		if now.Sub(seen) > 30*time.Second {
			delete(b.answered, groupID)
		}
	}

	if seen, ok := b.answered[msg.MediaGroupID]; ok && now.Sub(seen) < 30*time.Second {
		return false
	}

	b.answered[msg.MediaGroupID] = now
	return true
}

func (b *Bot) describePhoto(ctx context.Context, msg *models.Message) {
	b.answer(ctx, msg, "Опиши, что на этих изображениях, и выдели главное.")
}

// answer отвечает на вопрос, подмешивая контекст ветки, видео и фото.
func (b *Bot) answer(ctx context.Context, msg *models.Message, question string) {
	question = strings.TrimSpace(question)
	if question == "" {
		question = "Ответь на последнее сообщение в этом разговоре."
	}

	stopTyping := b.deps.TG.Typing(ctx, msg.Chat.ID)
	defer stopTyping()

	if reply := msg.ReplyToMessage; reply != nil {
		if answer, ok := b.videoAnswer(ctx, msg, reply, question); ok {
			b.send(ctx, msg, answer)
			return
		}
		if answer, ok := b.photoAnswer(ctx, msg, reply, question); ok {
			b.send(ctx, msg, answer)
			return
		}
	}

	if b.deps.Photo != nil && photo.Supported(msg) {
		if answer, ok := b.photoAnswer(ctx, msg, msg, question); ok {
			b.send(ctx, msg, answer)
			return
		}
	}

	prompt := b.answerPrompt(ctx, msg, question)

	ctx = honcho.WithChat(ctx, msg.Chat.ID)
	answer, err := b.deps.LLM.Complete(ctx, prompt)
	if err != nil {
		b.send(ctx, msg, "⚠️ "+tg.Escape(err.Error()))
		return
	}
	b.send(ctx, msg, tg.LLMText(answer))
}

// answerPrompt собирает промпт: сообщение-реплай отдельным блоком (его может
// написать другой человек или бот), затем история ветки до этого реплая,
// память о собеседниках и вопрос.
// Реплай не дублируется в истории: Context строится от его родителя.
func (b *Bot) answerPrompt(ctx context.Context, msg *models.Message, question string) string {
	var parts []string

	if quoted := quotedReply(msg, b.botUsername()); quoted != "" {
		parts = append(parts, "Сообщение, на которое ответили:\n"+quoted)
	}

	if b.deps.Dialog != nil {
		history := b.deps.Dialog.Context(msg.Chat.ID, b.deps.Dialog.Parent(msg.Chat.ID, replyID(msg)))
		if history != "" {
			parts = append(parts, "Контекст разговора:\n"+history)
		}
		// Свежие сообщения чата независимо от ветки реплаев: без них вопрос
		// «что говорил X» при сообщении без реплая вообще не видит чат.
		if recent := b.deps.Dialog.Recent(msg.Chat.ID, 25, 3000); recent != "" {
			parts = append(parts, "Последние сообщения чата (свежий контекст):\n"+recent)
		}
	}

	if roster := b.rosterPrompt(ctx, msg); roster != "" {
		parts = append(parts, "Участники чата (имя, username, ID — для поиска в памяти):\n"+roster)
	}

	if memory := b.memoryPrompt(ctx, msg, question); memory != "" {
		parts = append(parts, memory)
	}

	parts = append(parts, "Вопрос: "+question)
	return strings.Join(parts, "\n\n")
}

// rosterPrompt отдаёт компактный список участников чата: модели нужно видеть
// имена/username/ID, чтобы сопоставлять «хайзе»/«мистер ю» с участниками.
func (b *Bot) rosterPrompt(ctx context.Context, msg *models.Message) string {
	if b.deps.Memory == nil || msg == nil {
		return ""
	}
	refs := b.deps.Memory.Roster(ctx, msg.Chat.ID)
	if len(refs) == 0 {
		return ""
	}
	lines := make([]string, 0, len(refs))
	for _, ref := range refs {
		lines = append(lines, "- "+ref.Label)
	}
	return strings.Join(lines, "\n")
}

// memoryPrompt подмешивает долговременную память об авторе сообщения и о том,
// кому ответили. Если память выключена или пуста, блок не добавляется.
func (b *Bot) memoryPrompt(ctx context.Context, msg *models.Message, question string) string {
	if b.deps.Memory == nil || msg == nil {
		return ""
	}

	refs := make([]honcho.PeerRef, 0, 4)
	seen := make(map[string]bool, 4)
	add := func(from *models.User) {
		if from == nil || from.IsBot {
			return
		}
		id := strconv.FormatInt(from.ID, 10)
		if seen[id] {
			return
		}
		seen[id] = true
		refs = append(refs, honcho.PeerRef{ID: id, Label: userLabel(from)})
	}
	addMention := func(username string, user *models.User) {
		if user != nil {
			add(user)
			return
		}
		username = strings.TrimSpace(strings.TrimPrefix(username, "@"))
		if username == "" {
			return
		}
		if botUser := b.botUsername(); botUser != "" && strings.EqualFold(username, botUser) {
			return
		}
		resolveCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		id := b.deps.Memory.Resolve(resolveCtx, msg.Chat.ID, username)
		cancel()
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		refs = append(refs, honcho.PeerRef{ID: id, Label: "@" + username})
	}

	add(msg.From)
	if msg.ReplyToMessage != nil {
		add(msg.ReplyToMessage.From)
	}

	text := messageText(msg)
	entities := append([]models.MessageEntity{}, msg.Entities...)
	entities = append(entities, msg.CaptionEntities...)
	for _, entity := range entities {
		switch entity.Type {
		case models.MessageEntityTypeTextMention:
			addMention("", entity.User)
		case models.MessageEntityTypeMention:
			addMention(entityText(text, entity), nil)
		}
	}
	// Запасной путь: Telegram иногда не присылает entities, но @username в тексте есть.
	for _, match := range mentionPattern.FindAllString(text, -1) {
		addMention(match, nil)
	}
	// Настроенные прозвища («мистер ю», «хайзе»): подмешиваем память адресата
	// даже если модель не сопоставила прозвище с участником.
	for _, ref := range b.deps.Memory.Mentioned(msg.Chat.ID, text) {
		if seen[ref.ID] {
			continue
		}
		seen[ref.ID] = true
		refs = append(refs, ref)
	}

	return b.deps.Memory.Prompt(ctx, msg.Chat.ID, refs, question)
}

// entityText вырезает фрагмент сообщения по entity (offset/length в UTF-16).
func entityText(text string, entity models.MessageEntity) string {
	units := utf16.Encode([]rune(text))
	if entity.Offset < 0 || entity.Length <= 0 || entity.Offset+entity.Length > len(units) {
		return ""
	}
	return string(utf16.Decode(units[entity.Offset : entity.Offset+entity.Length]))
}

// quotedReply описывает сообщение, на которое ответили, и его автора.
func quotedReply(msg *models.Message, botUsername string) string {
	if msg == nil || msg.ReplyToMessage == nil {
		return ""
	}

	text := messageText(msg.ReplyToMessage)
	if text == "" {
		return ""
	}

	author := replyAuthor(msg.ReplyToMessage, botUsername)
	if author == "" {
		return text
	}
	return author + ": " + text
}

func replyAuthor(msg *models.Message, botUsername string) string {
	from := msg.From
	if from == nil {
		return ""
	}
	if from.IsBot || (botUsername != "" && strings.EqualFold(from.Username, botUsername)) {
		return "Ассистент"
	}

	name := userLabel(from)
	if name == "" {
		return "Пользователь"
	}
	return "Пользователь " + name
}

// userLabel — человеческое имя для промпта и метаданных памяти.
func userLabel(from *models.User) string {
	if from == nil {
		return ""
	}
	name := strings.TrimSpace(from.FirstName + " " + from.LastName)
	if name == "" {
		name = strings.TrimSpace(from.Username)
	}
	if name == "" && from.ID != 0 {
		name = strconv.FormatInt(from.ID, 10)
	}
	return name
}

func (b *Bot) botUsername() string {
	if b.deps.TG == nil {
		return ""
	}
	return b.deps.TG.Username()
}

func (b *Bot) videoAnswer(ctx context.Context, msg, reply *models.Message, question string) (string, bool) {
	if b.deps.Video == nil {
		return "", false
	}

	videoContext, ok := b.deps.Video.Context(ctx, msg.Chat.ID, reply.ID)
	if !ok {
		return "", false
	}

	prompt := "Пользователь спрашивает про видео, которое ты скачал.\n"
	if videoContext.Transcript != "" {
		prompt += "\nРаспознанная речь:\n" + videoContext.Transcript + "\n"
	}
	if len(videoContext.Frames) > 0 {
		prompt += fmt.Sprintf("\nНиже %d кадров из видео.\n", len(videoContext.Frames))
	}
	prompt += "\nВопрос: " + question

	answer, err := b.deps.LLM.CompleteWithImages(ctx, prompt, videoContext.Frames)
	if err != nil {
		return "⚠️ " + err.Error(), true
	}
	return tg.LLMText(answer), true
}

func (b *Bot) photoAnswer(ctx context.Context, msg, reply *models.Message, question string) (string, bool) {
	if b.deps.Photo == nil {
		return "", false
	}

	photoContext, ok := b.deps.Photo.Context(ctx, msg.Chat.ID, reply.ID)
	if !ok {
		return "", false
	}

	prompt := fmt.Sprintf(
		"Пользователь спрашивает про изображения (%d шт). Если это коллаж — номера ячеек идут по порядку.\n\nВопрос: %s",
		photoContext.Count, question,
	)

	answer, err := b.deps.LLM.CompleteWithImages(ctx, prompt, photoContext.Images)
	if err != nil {
		return "⚠️ " + err.Error(), true
	}
	return tg.LLMText(answer), true
}

func (b *Bot) send(ctx context.Context, msg *models.Message, text string) {
	b.sendIDs(ctx, msg, text)
}

// sendIDs отправляет сообщение и возвращает id всех его чанков.
func (b *Bot) sendIDs(ctx context.Context, msg *models.Message, text string) []int {
	ids, err := b.deps.TG.Send(ctx, msg.Chat.ID, msg.ID, text)
	if err != nil {
		b.deps.Logger.Printf("telegram: отправка не удалась: %v", err)
	}
	return ids
}

// sendStatus отправляет сообщение-статус и возвращает его id для будущей правки.
func (b *Bot) sendStatus(ctx context.Context, msg *models.Message, text string) int {
	ids := b.sendIDs(ctx, msg, text)
	if len(ids) == 0 {
		return 0
	}
	return ids[0]
}

// replaceOrSend переписывает сообщение-заглушку, а если её нет — отправляет новое.
// Возвращает id всех сообщений ответа, чтобы привязать их к сессии.
func (b *Bot) replaceOrSend(ctx context.Context, msg *models.Message, messageID int, text string) []int {
	if messageID == 0 {
		return b.sendIDs(ctx, msg, text)
	}
	ids, err := b.deps.TG.Replace(ctx, msg.Chat.ID, messageID, text)
	if err != nil {
		b.deps.Logger.Printf("telegram: правка не удалась: %v", err)
		return b.sendIDs(ctx, msg, text)
	}
	return ids
}

func replyID(msg *models.Message) int {
	if msg.ReplyToMessage != nil {
		return msg.ReplyToMessage.ID
	}
	return 0
}

func isReplyToBot(msg *models.Message, store *dialog.Store, botUsername string) bool {
	if msg.ReplyToMessage == nil {
		return false
	}
	if store.IsBot(msg.Chat.ID, msg.ReplyToMessage.ID) {
		return true
	}
	// После перезапуска память диалогов пуста: узнаём себя по username в reply_to_message.
	from := msg.ReplyToMessage.From
	return from != nil && botUsername != "" && strings.EqualFold(from.Username, botUsername)
}

// silentReply сообщает, что сообщение — реплай на бота, начинающийся с "+":
// такой пост бот пропускает молча.
func silentReply(msg *models.Message, text string, store *dialog.Store, botUsername string) bool {
	if !strings.HasPrefix(strings.TrimSpace(text), "+") {
		return false
	}
	return isReplyToBot(msg, store, botUsername)
}

// stripMention убирает @username бота и сообщает, было ли упоминание.
func stripMention(text, username string) (string, bool) {
	if username == "" {
		return text, false
	}

	mention := "@" + strings.ToLower(username)
	lower := strings.ToLower(text)
	index := strings.Index(lower, mention)
	if index < 0 {
		return text, false
	}

	return strings.TrimSpace(text[:index] + text[index+len(mention):]), true
}

// splitCommand отделяет первую команду от аргумента.
func splitCommand(text string) (string, string) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", ""
	}

	command := strings.TrimPrefix(fields[0], "/")
	if index := strings.IndexByte(command, '@'); index > 0 {
		command = command[:index]
	}
	command = strings.ToLower(command)

	if len(fields) == 1 {
		return command, ""
	}

	rest := strings.Join(fields[1:], " ")
	return command, rest
}

func firstLink(text string) string {
	match := linkPattern.FindString(text)
	return strings.TrimRight(match, ".,;:!?)»")
}
