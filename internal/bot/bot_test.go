package bot

import (
	"context"
	"testing"

	"github.com/go-telegram/bot/models"

	"github.com/soulfire330/superhikkabot/internal/config"
	"github.com/soulfire330/superhikkabot/internal/dialog"
)

func TestStripMention(t *testing.T) {
	cases := []struct {
		text      string
		want      string
		mentioned bool
	}{
		{"@mybot что это", "что это", true},
		{"глянь @MyBot", "глянь", true},
		{"без упоминания", "без упоминания", false},
		{"@mybot", "", true},
	}

	for _, item := range cases {
		got, mentioned := stripMention(item.text, "mybot")
		if got != item.want || mentioned != item.mentioned {
			t.Errorf("stripMention(%q) = %q, %v; хотим %q, %v", item.text, got, mentioned, item.want, item.mentioned)
		}
	}
}

func TestSplitCommand(t *testing.T) {
	cases := []struct {
		text    string
		command string
		rest    string
	}{
		{"/start", "start", ""},
		{"open как дела", "open", "как дела"},
		{"бро как дела", "бро", "как дела"},
		{"tldr https://example.com/a b", "tldr", "https://example.com/a b"},
		{"/dev@mybot добавь ping", "dev", "добавь ping"},
		{"просто текст", "просто", "текст"},
	}

	for _, item := range cases {
		command, rest := splitCommand(item.text)
		if command != item.command || rest != item.rest {
			t.Errorf("splitCommand(%q) = %q, %q; хотим %q, %q", item.text, command, rest, item.command, item.rest)
		}
	}
}

func TestFirstLink(t *testing.T) {
	cases := map[string]string{
		"смотри https://example.com/post.": "https://example.com/post",
		"текст https://youtu.be/abc и ещё": "https://youtu.be/abc",
		"(https://example.com/a?b=1)":      "https://example.com/a?b=1",
		"без ссылки":                       "",
	}

	for text, want := range cases {
		if got := firstLink(text); got != want {
			t.Errorf("firstLink(%q) = %q, хотим %q", text, got, want)
		}
	}
}

func TestAllowed(t *testing.T) {
	router := New(Deps{Config: &config.Config{Telegram: config.Telegram{
		AllowedChats: []int64{-100},
		AdminUsers:   []int64{5},
	}}})

	cases := []struct {
		name string
		msg  *models.Message
		want bool
	}{
		{"разрешённый чат", &models.Message{Chat: models.Chat{ID: -100}, From: &models.User{ID: 1}}, true},
		{"личка админа", &models.Message{Chat: models.Chat{ID: 5, Type: "private"}, From: &models.User{ID: 5}}, true},
		{"админ в чужой группе", &models.Message{Chat: models.Chat{ID: -200, Type: "supergroup"}, From: &models.User{ID: 5}}, false},
		{"посторонний в личке", &models.Message{Chat: models.Chat{ID: 9, Type: "private"}, From: &models.User{ID: 9}}, false},
		{"посторонний в группе", &models.Message{Chat: models.Chat{ID: -200}, From: &models.User{ID: 9}}, false},
	}

	for _, item := range cases {
		if got := router.allowed(item.msg); got != item.want {
			t.Errorf("%s: allowed = %v, хотели %v", item.name, got, item.want)
		}
	}
}

func TestIgnoresStrangers(t *testing.T) {
	router := New(Deps{Config: &config.Config{Telegram: config.Telegram{AllowedChats: []int64{-100}}}})

	// Зависимости роутера nil: если посторонний проскочит фильтр, будет паника.
	// Ничего не должно произойти — в этом и проверка.
	messages := []*models.Message{
		{Chat: models.Chat{ID: 7, Type: "private"}, From: &models.User{ID: 7}, Text: "/start"},
		{Chat: models.Chat{ID: -200}, From: &models.User{ID: 8}, Text: "/dev добавь ping"},
		{Chat: models.Chat{ID: 9, Type: "private"}, From: &models.User{ID: 9}, Text: "привет"},
	}

	for _, msg := range messages {
		router.Handle(context.Background(), msg)
	}
}

func TestDevPromptKeepsReplyText(t *testing.T) {
	cases := []struct {
		name string
		msg  *models.Message
		want string
	}{
		{
			name: "реплай с текстом",
			msg:  &models.Message{ReplyToMessage: &models.Message{Text: "вот такой баг"}},
			want: "Задача:\nпочини\n\nСообщение, на которое ответили (его текст):\nвот такой баг",
		},
		{
			name: "реплай на подпись к фото",
			msg:  &models.Message{ReplyToMessage: &models.Message{Caption: "скриншот ошибки"}},
			want: "Задача:\nпочини\n\nСообщение, на которое ответили (его текст):\nскриншот ошибки",
		},
		{
			name: "без реплая",
			msg:  &models.Message{},
			want: "почини",
		},
		{
			name: "реплай без текста",
			msg:  &models.Message{ReplyToMessage: &models.Message{}},
			want: "почини",
		},
	}

	for _, item := range cases {
		if got := devPrompt(item.msg, "почини"); got != item.want {
			t.Errorf("%s: devPrompt = %q, хотели %q", item.name, got, item.want)
		}
	}
}

func TestAnswerPromptQuotesReply(t *testing.T) {
	store := dialog.NewStore()
	store.Record(-100, 10, 0, "раньше в чате", "", false)
	store.Record(-100, 11, 10, "текст человека", "", false)
	store.Record(-100, 12, 11, "open о чём это?", "", false)

	router := New(Deps{Dialog: store})
	msg := &models.Message{
		ID:   12,
		Chat: models.Chat{ID: -100},
		ReplyToMessage: &models.Message{
			ID:   11,
			Text: "текст человека",
			From: &models.User{ID: 5, FirstName: "Иван"},
		},
	}

	got := router.answerPrompt(context.Background(), msg, "о чём это?")
	want := "Сообщение, на которое ответили:\nПользователь Иван: текст человека\n\n" +
		"Контекст разговора:\nраньше в чате\n\n" +
		"Последние сообщения чата (свежий контекст):\nПользователь: раньше в чате\nПользователь: текст человека\nПользователь: open о чём это?\n\n" +
		"Вопрос: о чём это?"
	if got != want {
		t.Errorf("answerPrompt = %q, хотим %q", got, want)
	}
}

func TestAnswerPromptQuotesReplyOutsideHistory(t *testing.T) {
	router := New(Deps{Dialog: dialog.NewStore()})
	msg := &models.Message{
		ID:   12,
		Chat: models.Chat{ID: -100},
		ReplyToMessage: &models.Message{
			ID:   99,
			Text: "старое сообщение до рестарта",
			From: &models.User{ID: 5, Username: "guest"},
		},
	}

	got := router.answerPrompt(context.Background(), msg, "разбери")
	want := "Сообщение, на которое ответили:\nПользователь guest: старое сообщение до рестарта\n\n" +
		"Вопрос: разбери"
	if got != want {
		t.Errorf("answerPrompt = %q, хотим %q", got, want)
	}
}

func TestAnswerPromptWithoutReply(t *testing.T) {
	router := New(Deps{Dialog: dialog.NewStore()})
	msg := &models.Message{ID: 12, Chat: models.Chat{ID: -100}}

	if got, want := router.answerPrompt(context.Background(), msg, "вопрос"), "Вопрос: вопрос"; got != want {
		t.Errorf("answerPrompt = %q, хотим %q", got, want)
	}
}

func TestMessageText(t *testing.T) {
	cases := []struct {
		name string
		msg  *models.Message
		want string
	}{
		{"текст", &models.Message{Text: " привет "}, "привет"},
		{"подпись к фото", &models.Message{Caption: "подпись"}, "подпись"},
		{"пусто", &models.Message{}, ""},
		{"nil", nil, ""},
	}

	for _, item := range cases {
		if got := messageText(item.msg); got != item.want {
			t.Errorf("%s: messageText = %q, хотели %q", item.name, got, item.want)
		}
	}
}

func TestSilentReply(t *testing.T) {
	store := dialog.NewStore()
	store.Record(-100, 10, 0, "ответ бота", "", true)

	cases := []struct {
		name string
		msg  *models.Message
		text string
		want bool
	}{
		{
			name: "плюс в реплае на бота",
			msg:  &models.Message{Chat: models.Chat{ID: -100}, ReplyToMessage: &models.Message{ID: 10}},
			text: "+",
			want: true,
		},
		{
			name: "плюс с текстом в реплае на бота",
			msg:  &models.Message{Chat: models.Chat{ID: -100}, ReplyToMessage: &models.Message{ID: 10}},
			text: " + просто заметка",
			want: true,
		},
		{
			name: "плюс без реплая на бота",
			msg:  &models.Message{Chat: models.Chat{ID: -100}, ReplyToMessage: &models.Message{ID: 11}},
			text: "+ не игнорировать",
			want: false,
		},
		{
			name: "без плюса реплай на бота",
			msg:  &models.Message{Chat: models.Chat{ID: -100}, ReplyToMessage: &models.Message{ID: 10}},
			text: "обычный вопрос",
			want: false,
		},
		{
			name: "плюс не в начале",
			msg:  &models.Message{Chat: models.Chat{ID: -100}, ReplyToMessage: &models.Message{ID: 10}},
			text: "это + не в начале",
			want: false,
		},
	}

	for _, item := range cases {
		if got := silentReply(item.msg, item.text, store, "mybot"); got != item.want {
			t.Errorf("%s: silentReply = %v, хотели %v", item.name, got, item.want)
		}
	}
}

func TestPDFDocument(t *testing.T) {
	pdfByMime := &models.Message{Document: &models.Document{MimeType: "application/pdf", FileName: "scan.bin"}}
	pdfByName := &models.Message{Document: &models.Document{MimeType: "application/octet-stream", FileName: "paper.PDF"}}
	notPDF := &models.Message{Document: &models.Document{MimeType: "text/plain", FileName: "notes.txt"}}

	if pdfDocument(pdfByMime) == nil {
		t.Error("ждали PDF по MIME-типу")
	}
	if pdfDocument(pdfByName) == nil {
		t.Error("ждали PDF по расширению")
	}
	if pdfDocument(notPDF) != nil {
		t.Error("текстовый файл PDF-ом не считается")
	}
	if pdfDocument(&models.Message{}) != nil || pdfDocument(nil) != nil {
		t.Error("сообщение без документа PDF-ом не считается")
	}
}

func TestHandleEditUpdatesDialog(t *testing.T) {
	store := dialog.NewStore()
	router := New(Deps{
		Config: &config.Config{Telegram: config.Telegram{AllowedChats: []int64{-100}}},
		Dialog: store,
	})
	store.Record(-100, 12, 0, "старый текст", "", false)

	router.HandleEdit(context.Background(), &models.Message{
		ID:       12,
		Chat:     models.Chat{ID: -100},
		From:     &models.User{ID: 5},
		Text:     "исправленный текст",
		EditDate: 1765100000,
	})

	if got := store.Context(-100, 12); got != "исправленный текст" {
		t.Fatalf("dialog = %q", got)
	}
}

func TestMediaType(t *testing.T) {
	cases := []struct {
		name string
		msg  *models.Message
		want string
	}{
		{"photo", &models.Message{Photo: []models.PhotoSize{{}}}, "photo"},
		{"video", &models.Message{Video: &models.Video{}}, "video"},
		{"document", &models.Message{Document: &models.Document{}}, "document"},
		{"none", &models.Message{}, ""},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			if got := mediaType(item.msg); got != item.want {
				t.Fatalf("mediaType = %q, хотели %q", got, item.want)
			}
		})
	}
}

func TestForwardInfoChannel(t *testing.T) {
	info := forwardInfo(&models.MessageOrigin{
		Type: models.MessageOriginTypeChannel,
		MessageOriginChannel: &models.MessageOriginChannel{
			Chat:      models.Chat{ID: -100, Title: "News"},
			MessageID: 7,
			Date:      1765100000,
		},
	})
	if info["chat_id"] != int64(-100) || info["chat_title"] != "News" || info["message_id"] != 7 {
		t.Fatalf("forwardInfo = %+v", info)
	}
}

func TestWordCount(t *testing.T) {
	cases := map[string]int{
		"":             0,
		"да":           1,
		"ну ок":        2,
		"+++":          0,
		"суймасёё":     1,
		"привет, мир":  2,
		"я люблю суши": 3,
		"я устала охх": 3,
		"2 кота":       2,
	}
	for text, want := range cases {
		if got := wordCount(text); got != want {
			t.Errorf("wordCount(%q) = %d, хотели %d", text, got, want)
		}
	}
}

func TestMemorySkipped(t *testing.T) {
	cases := []struct {
		name string
		msg  *models.Message
		text string
		min  int
		want bool
	}{
		{"переслано от человека", &models.Message{ForwardOrigin: &models.MessageOrigin{Type: models.MessageOriginTypeUser}}, "я люблю суши", 3, true},
		{"автопересылка", &models.Message{IsAutomaticForward: true}, "я люблю суши", 3, true},
		{"пост от имени канала", &models.Message{SenderChat: &models.Chat{ID: -100}}, "я люблю суши", 3, true},
		{"короче порога", &models.Message{}, "ну ок", 3, true},
		{"пусто", &models.Message{}, "", 3, true},
		{"ровно три слова", &models.Message{}, "я люблю суши", 3, false},
		{"порог выключен", &models.Message{}, "да", 0, false},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			if got := memorySkipped(item.msg, item.text, item.min); got != item.want {
				t.Fatalf("memorySkipped = %v, хотели %v", got, item.want)
			}
		})
	}
}
