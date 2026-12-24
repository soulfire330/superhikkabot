package media

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/soulfire330/superhikkabot/internal/tg"
)

const (
	queueCapacity   = 50
	placeholderText = "⏳ Downloading…"
)

// Config — настройки фоновой очереди.
type Config struct {
	TempDir string
	Timeout time.Duration
}

// Request — задание на скачивание.
type Request struct {
	ChatID      int64
	ReplyTo     int
	Placeholder int
	URL         string
}

// Service качает медиа в единственном воркере, чтобы не блокировать остальных.
type Service struct {
	tg         *tg.Client
	downloader *CLIDownloader
	cfg        Config
	logger     *log.Logger

	video VideoSaver
	photo PhotoSaver

	jobs      chan Request
	wg        sync.WaitGroup
	startOnce sync.Once
	stopOnce  sync.Once
	stop      chan struct{}
}

// NewService собирает сервис.
func NewService(client *tg.Client, downloader *CLIDownloader, cfg Config, logger *log.Logger) *Service {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Minute
	}

	return &Service{
		tg:         client,
		downloader: downloader,
		cfg:        cfg,
		logger:     logger,
		jobs:       make(chan Request, queueCapacity),
		stop:       make(chan struct{}),
	}
}

// SetVideoSaver подключает хранилище артефактов видео.
func (s *Service) SetVideoSaver(saver VideoSaver) { s.video = saver }

// SetPhotoSaver подключает кэш отправленных фото.
func (s *Service) SetPhotoSaver(saver PhotoSaver) { s.photo = saver }

// Start поднимает воркер.
func (s *Service) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		s.wg.Add(1)
		go s.worker(ctx)
	})
}

// Stop дожидается текущего задания и выходит.
func (s *Service) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	s.wg.Wait()
}

func (s *Service) worker(ctx context.Context) {
	defer s.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case job := <-s.jobs:
			s.run(ctx, job)
		}
	}
}

// Submit ставит ссылку в очередь: сначала плейсхолдер, потом задание.
func (s *Service) Submit(ctx context.Context, chatID int64, replyTo int, url string) error {
	ids, err := s.tg.Send(ctx, chatID, replyTo, placeholderText)
	if err != nil {
		return err
	}

	placeholder := 0
	if len(ids) > 0 {
		placeholder = ids[0]
	}

	select {
	case s.jobs <- Request{ChatID: chatID, ReplyTo: replyTo, Placeholder: placeholder, URL: url}:
		return nil
	default:
		if placeholder != 0 {
			_ = s.tg.Edit(ctx, chatID, placeholder, "Too many downloads, try again later.")
		}
		return errors.New("download queue is full")
	}
}

func (s *Service) run(parent context.Context, req Request) {
	ctx, cancel := context.WithTimeout(parent, s.cfg.Timeout)
	defer cancel()

	tmp, err := os.MkdirTemp(s.cfg.TempDir, "media-")
	if err != nil {
		s.fail(ctx, req, fmt.Errorf("temp directory: %w", err))
		return
	}
	defer os.RemoveAll(tmp)

	target, ok := Parse(req.URL)
	if !ok {
		s.fail(ctx, req, ErrUnsupported)
		return
	}

	started := time.Now()
	got, err := s.downloader.Download(ctx, target, tmp)
	if err != nil {
		s.fail(ctx, req, err)
		return
	}
	s.logger.Printf("media: %s → %s за %s", target.Platform, got.Kind, time.Since(started).Round(time.Second))

	switch got.Kind {
	case KindVideo:
		s.sendVideo(ctx, req, got)
	case KindPhoto:
		s.sendPhotos(ctx, req, target, got)
	default:
		s.fail(ctx, req, fmt.Errorf("unknown media kind"))
	}
}

func (s *Service) sendVideo(ctx context.Context, req Request, got Downloaded) {
	id := 0
	if req.Placeholder != 0 {
		// Плейсхолдер превращается в видео на месте: без новых сообщений и удалений.
		if err := s.tg.EditVideo(ctx, req.ChatID, req.Placeholder, got.VideoPath, got.Width, got.Height, got.Duration); err == nil {
			id = req.Placeholder
		} else {
			s.logger.Printf("media: плейсхолдер не заменён видео: %v", err)
		}
	}

	if id == 0 {
		sent, err := s.tg.SendVideo(ctx, req.ChatID, req.ReplyTo, got.VideoPath, got.Width, got.Height, got.Duration)
		if err != nil {
			s.fail(ctx, req, fmt.Errorf("video was not sent: %w", err))
			return
		}
		id = sent
		s.removePlaceholder(ctx, req)
	}

	if s.video == nil {
		return
	}
	if err := s.video.SaveVideo(ctx, req.URL, got.VideoPath, req.ChatID, id, got.Duration); err != nil {
		s.logger.Printf("media: артефакты видео не сохранены: %v", err)
	}
}

func (s *Service) sendPhotos(ctx context.Context, req Request, target Target, got Downloaded) {
	if req.Placeholder != 0 && len(got.ImagePaths) == 1 {
		if err := s.tg.EditPhoto(ctx, req.ChatID, req.Placeholder, got.ImagePaths[0]); err == nil {
			if s.photo != nil {
				if err := s.photo.BindGroup(ctx, req.URL, got.ImagePaths, req.ChatID, []int{req.Placeholder}); err != nil {
					s.logger.Printf("media: копии фото не сохранены: %v", err)
				}
			}
			return
		} else {
			s.logger.Printf("media: плейсхолдер не заменён фото: %v", err)
		}
	}

	// Фотопосты TikTok отправляем одной каруселью-слайдшоу, а не альбомом
	// отдельных картинок.
	var (
		ids []int
		err error
	)
	if target.Platform == PlatformTikTok && len(got.ImagePaths) > 1 {
		ids, err = s.tg.SendPhotoCarousel(ctx, req.ChatID, req.ReplyTo, got.ImagePaths)
	} else {
		ids, err = s.tg.SendPhotos(ctx, req.ChatID, req.ReplyTo, got.ImagePaths)
	}
	if err != nil {
		s.fail(ctx, req, fmt.Errorf("photos were not sent: %w", err))
		return
	}

	s.removePlaceholder(ctx, req)

	if s.photo == nil || len(ids) == 0 {
		return
	}
	if err := s.photo.BindGroup(ctx, req.URL, got.ImagePaths, req.ChatID, ids); err != nil {
		s.logger.Printf("media: копии фото не сохранены: %v", err)
	}
}

func (s *Service) removePlaceholder(ctx context.Context, req Request) {
	if req.Placeholder == 0 {
		return
	}
	if err := s.tg.Delete(ctx, req.ChatID, req.Placeholder); err != nil {
		s.logger.Printf("media: плейсхолдер не удалён: %v", err)
	}
}

// fail показывает причину в плейсхолдере человеческим языком.
// Редактирование сообщения не должно зависеть от истёкшего дедлайна
// самой загрузки, иначе пользователь навсегда остаётся на «⏳ Downloading…».
func (s *Service) fail(parent context.Context, req Request, err error) {
	s.logger.Printf("media: %s: %v", req.URL, err)
	if req.Placeholder == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
	defer cancel()
	_ = s.tg.Edit(ctx, req.ChatID, req.Placeholder, failText(err))
}

func failText(err error) string {
	switch {
	case errors.Is(err, ErrUnsupported):
		return "I cannot handle this link: only TikTok and Instagram are supported."
	case errors.Is(err, ErrTooLarge):
		return "⚠️ The file is larger than 50 MB, Telegram will not accept it."
	case errors.Is(err, ErrTooLong):
		return "⚠️ The video is too long."
	case errors.Is(err, ErrNoMedia):
		return "⚠️ The link opened, but there is no media there."
	case errors.Is(err, ErrUnavailable):
		return "⚠️ This post is unavailable: it may have been deleted, made private, or blocked in the bot's region."
	case errors.Is(err, context.DeadlineExceeded):
		return "⚠️ The download timed out."
	default:
		return "⚠️ Download failed: " + err.Error()
	}
}
