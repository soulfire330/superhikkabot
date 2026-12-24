package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/soulfire330/superhikkabot/internal/proxy"
)

const (
	// Bot API принимает фото не больше 10 МБ.
	maxPhotoSize   = 10 << 20
	maxCommandTail = 1200
)

var (
	videoExtensions = map[string]bool{".mp4": true, ".webm": true, ".mkv": true, ".mov": true, ".m4v": true}
	imageExtensions = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true}
)

// CLIConfig — настройки CLI-загрузчика.
type CLIConfig struct {
	YTDLP       string
	GalleryDL   string
	Proxy       string
	CookiesFile string
	MaxFileSize int64
	MaxDuration int
	// Retries — сколько дополнительных попыток делать при временных сетевых ошибках.
	Retries int
	// TikTokFallbackURL — публичный JSON-резолвер TikTok на случай, когда сам
	// TikTok отдаёт видео только части регионов или сеть подтормаживает.
	// Пусто — fallback выключен.
	TikTokFallbackURL string
	// AttemptTimeout — потолок на одну попытку yt-dlp/gallery-dl.
	// Без него зависший CLI съедает весь бюджет запроса и ретраи не запускаются.
	AttemptTimeout time.Duration
	// FallbackTimeout — потолок на резолвер TikTok.
	FallbackTimeout time.Duration
}

// CLIDownloader скачивает медиа через yt-dlp (видео) и gallery-dl (фото).
type CLIDownloader struct {
	cfg        CLIConfig
	httpClient *http.Client
}

// NewCLIDownloader собирает загрузчик. Пустые пути заменяются на yt-dlp и gallery-dl из PATH.
func NewCLIDownloader(cfg CLIConfig) *CLIDownloader {
	if cfg.YTDLP == "" {
		cfg.YTDLP = "yt-dlp"
	}
	if cfg.GalleryDL == "" {
		cfg.GalleryDL = "gallery-dl"
	}
	if cfg.MaxFileSize <= 0 {
		cfg.MaxFileSize = 50 << 20
	}
	if cfg.MaxDuration <= 0 {
		cfg.MaxDuration = 600
	}
	if cfg.Retries < 0 {
		cfg.Retries = 0
	}
	if cfg.AttemptTimeout <= 0 {
		cfg.AttemptTimeout = 60 * time.Second
	}
	if cfg.FallbackTimeout <= 0 {
		cfg.FallbackTimeout = 60 * time.Second
	}

	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}

	// Резолв коротких ссылок (vm.tiktok.com, instagram) должен ходить тем же
	// путём, что и сами yt-dlp/gallery-dl: иначе из РФ редирект просто не отдаётся.
	if cfg.Proxy != "" {
		transport, err := proxy.Transport(cfg.Proxy)
		if err != nil {
			log.Printf("media: прокси %q не поднялся: %v", cfg.Proxy, err)
		} else {
			client.Transport = transport
		}
	}

	return &CLIDownloader{
		cfg:        cfg,
		httpClient: client,
	}
}

// Download скачивает медиа по ссылке во временный каталог dir.
func (d *CLIDownloader) Download(ctx context.Context, target Target, dir string) (Downloaded, error) {
	target = d.resolve(ctx, target)

	switch target.Platform {
	case PlatformTikTok:
		got, err := d.downloadTikTok(ctx, target, dir)
		if err == nil || ctx.Err() != nil || !isFallbackWorthy(err) {
			return got, err
		}
		return d.fallbackTikTok(ctx, target, dir, err)

	case PlatformInstagram:
		switch target.Kind {
		case KindPhoto:
			return d.downloadPhotos(ctx, target, filepath.Join(dir, "photo"))
		case KindVideo:
			return d.downloadVideo(ctx, target, filepath.Join(dir, "video"))
		default:
			// Instagram /p/ — сначала галерея: карусель из фото встречается чаще.
			got, err := d.downloadPhotos(ctx, target, filepath.Join(dir, "photo"))
			if err == nil {
				return got, nil
			}
			if errors.Is(err, ErrTooLarge) || errors.Is(err, ErrTooLong) {
				return Downloaded{}, err
			}
			return d.downloadVideo(ctx, target, filepath.Join(dir, "video"))
		}
	}

	return Downloaded{}, ErrUnsupported
}

// downloadTikTok пробует основной путь (yt-dlp и/или gallery-dl).
// Fallback запускается уже в Download, чтобы на короткой ссылке не дёргать
// его дважды и не тратить бюджет на длинную цепочку из шести попыток CLI.
func (d *CLIDownloader) downloadTikTok(ctx context.Context, target Target, dir string) (Downloaded, error) {
	switch target.Kind {
	case KindPhoto:
		return d.downloadPhotos(ctx, target, filepath.Join(dir, "photo"))
	case KindVideo:
		return d.downloadVideo(ctx, target, filepath.Join(dir, "video"))
	default:
		// Короткая ссылка: чаще видео, но бывает и фотопост.
		got, err := d.downloadVideo(ctx, target, filepath.Join(dir, "video"))
		if err == nil || ctx.Err() != nil ||
			errors.Is(err, ErrTooLarge) || errors.Is(err, ErrTooLong) {
			return got, err
		}
		return d.downloadPhotos(ctx, target, filepath.Join(dir, "photo"))
	}
}

func (d *CLIDownloader) resolve(ctx context.Context, target Target) Target {
	if !target.Short {
		return target
	}

	finalURL, err := d.resolveRedirect(ctx, target.URL)
	if err != nil {
		log.Printf("media: короткая ссылка %q не разрешилась: %v", target.URL, err)
		return target
	}

	resolved, ok := Parse(finalURL)
	if !ok {
		return target
	}
	return resolved
}

func (d *CLIDownloader) resolveRedirect(ctx context.Context, rawURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "*/*")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	return resp.Request.URL.String(), nil
}

func (d *CLIDownloader) downloadVideo(ctx context.Context, target Target, dir string) (Downloaded, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Downloaded{}, fmt.Errorf("creating temp directory: %w", err)
	}

	if err := d.runWithRetries(ctx, d.cfg.YTDLP, d.ytdlpArgs(target, dir)); err != nil {
		return Downloaded{}, err
	}

	files := collectFiles(dir, videoExtensions)
	if len(files) == 0 {
		return Downloaded{}, fmt.Errorf("%w: yt-dlp produced no video file", ErrNoMedia)
	}

	path := pickLargest(files)
	if err := d.validate(path); err != nil {
		return Downloaded{}, err
	}

	width, height, duration, err := probeVideo(ctx, path)
	if err != nil {
		return Downloaded{}, err
	}
	if d.cfg.MaxDuration > 0 && duration > d.cfg.MaxDuration {
		return Downloaded{}, fmt.Errorf("%w: %d seconds", ErrTooLong, duration)
	}

	return Downloaded{Kind: KindVideo, VideoPath: path, Width: width, Height: height, Duration: duration}, nil
}

func (d *CLIDownloader) downloadPhotos(ctx context.Context, target Target, dir string) (Downloaded, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Downloaded{}, fmt.Errorf("creating temp directory: %w", err)
	}

	if err := d.runWithRetries(ctx, d.cfg.GalleryDL, d.galleryArgs(target, dir)); err != nil {
		return Downloaded{}, err
	}

	images := collectFiles(dir, imageExtensions)
	if len(images) > 0 {
		filtered := images[:0]
		for _, path := range images {
			info, err := os.Stat(path)
			if err != nil {
				return Downloaded{}, fmt.Errorf("checking photos: %w", err)
			}
			if info.Size() > maxPhotoSize {
				continue
			}
			filtered = append(filtered, path)
		}
		if len(filtered) == 0 {
			return Downloaded{}, fmt.Errorf("%w: all photos are larger than 10 MB", ErrTooLarge)
		}
		return Downloaded{Kind: KindPhoto, ImagePaths: filtered}, nil
	}

	// Instagram /p/ иногда оказывается видео, а не фотопостом.
	videos := collectFiles(dir, videoExtensions)
	if len(videos) == 0 {
		return Downloaded{}, fmt.Errorf("%w: gallery-dl produced neither photos nor video", ErrNoMedia)
	}

	path := pickLargest(videos)
	if err := d.validate(path); err != nil {
		return Downloaded{}, err
	}
	width, height, duration, err := probeVideo(ctx, path)
	if err != nil {
		return Downloaded{}, err
	}
	if d.cfg.MaxDuration > 0 && duration > d.cfg.MaxDuration {
		return Downloaded{}, fmt.Errorf("%w: %d seconds", ErrTooLong, duration)
	}

	return Downloaded{Kind: KindVideo, VideoPath: path, Width: width, Height: height, Duration: duration}, nil
}

func (d *CLIDownloader) ytdlpArgs(target Target, dir string) []string {
	format := "best[ext=mp4][acodec!=none]/best[ext=mp4]/best"

	args := []string{
		"--no-playlist",
		"--no-warnings",
		"--no-progress",
		"--no-mtime",
		"--no-write-thumbnail",
		"--no-write-subs",
		"--no-write-auto-subs",
		"--paths", dir,
		"-o", "%(id)s.%(ext)s",
		"--format", format,
		"--merge-output-format", "mp4",
		"--max-filesize", strconv.FormatInt(d.cfg.MaxFileSize, 10),
		"--socket-timeout", "15",
		"--retries", "1",
		"--fragment-retries", "1",
	}

	if d.cfg.Proxy != "" {
		args = append(args, "--proxy", d.cfg.Proxy)
	}
	if d.cfg.CookiesFile != "" {
		args = append(args, "--cookies", d.cfg.CookiesFile)
	}

	return append(args, target.URL)
}

func (d *CLIDownloader) galleryArgs(target Target, dir string) []string {
	args := []string{"--destination", dir, "--no-mtime", "--no-input"}

	if d.cfg.Proxy != "" {
		args = append(args, "--proxy", d.cfg.Proxy)
	}
	if d.cfg.CookiesFile != "" {
		args = append(args, "--cookies", d.cfg.CookiesFile)
	}

	return append(args, target.URL)
}

func (d *CLIDownloader) validate(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("checking file: %w", err)
	}
	if info.Size() > d.cfg.MaxFileSize {
		return fmt.Errorf("%w: %d bytes", ErrTooLarge, info.Size())
	}
	return nil
}

// isFallbackWorthy отличает ошибки, где другой резолвер может помочь, от
// постоянных (пост слишком большой/длинный, медиа нет, неподдерживаемая ссылка).
// Раньше fallback вызывался только при региональной блокировке; из-за этого
// зависший через прокси yt-dlp просто выжидал весь таймаут и возвращал
// «The download timed out», хотя tikwm отдавал тот же ролик за несколько секунд.
func isFallbackWorthy(err error) bool {
	if err == nil || errors.Is(err, ErrTooLarge) || errors.Is(err, ErrTooLong) ||
		errors.Is(err, ErrNoMedia) || errors.Is(err, ErrUnsupported) {
		return false
	}
	return isTikTokUnavailable(err) || isTransientError(err)
}

// fallbackTikTok пробует публичный JSON-резолвер, когда основной путь упёрся
// в регион или в сетевой сбой/таймаут. Ограничиваем его отдельным дедлайном,
// чтобы он не съел остаток бюджета целиком.
func (d *CLIDownloader) fallbackTikTok(ctx context.Context, target Target, dir string, original error) (Downloaded, error) {
	if d.cfg.TikTokFallbackURL == "" {
		if isTikTokUnavailable(original) {
			return Downloaded{}, fmt.Errorf("%w: %v", ErrUnavailable, original)
		}
		return Downloaded{}, original
	}

	ctx, cancel := context.WithTimeout(ctx, d.cfg.FallbackTimeout)
	defer cancel()

	got, err := d.downloadTikTokFallback(ctx, target, dir)
	if err == nil {
		log.Printf("media: TikTok fallback сработал после ошибки: %v", original)
		return got, nil
	}

	log.Printf("media: TikTok fallback не сработал: %v (исходная ошибка: %v)", err, original)
	if isTikTokUnavailable(original) {
		return Downloaded{}, fmt.Errorf("%w: %v", ErrUnavailable, original)
	}
	return Downloaded{}, original
}

func isTikTokUnavailable(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"status code 10231", // регион/платный доступ
		"status code 10204", // TikTok не отдаёт пост этому IP
		"region locked",
		"video not available",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

type tikwmResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Play     string   `json:"play"`
		HDPlay   string   `json:"hdplay"`
		WMPlay   string   `json:"wmplay"`
		Duration int      `json:"duration"`
		Images   []string `json:"images"`
	} `json:"data"`
}

func (d *CLIDownloader) downloadTikTokFallback(ctx context.Context, target Target, dir string) (Downloaded, error) {
	payload, err := d.fetchTikTokFallback(ctx, target.URL)
	if err != nil {
		return Downloaded{}, err
	}
	data := payload.Data
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Downloaded{}, fmt.Errorf("creating temp directory: %w", err)
	}

	if len(data.Images) > 0 {
		var paths []string
		for i, imageURL := range data.Images {
			path := filepath.Join(dir, fmt.Sprintf("tiktok-%02d.jpg", i+1))
			if err := d.downloadFile(ctx, imageURL, path, maxPhotoSize); err != nil {
				if errors.Is(err, ErrTooLarge) {
					continue
				}
				return Downloaded{}, err
			}
			paths = append(paths, path)
		}
		if len(paths) == 0 {
			return Downloaded{}, fmt.Errorf("%w: all photos are larger than 10 MB", ErrTooLarge)
		}
		return Downloaded{Kind: KindPhoto, ImagePaths: paths}, nil
	}

	mediaURL := data.HDPlay
	if mediaURL == "" {
		mediaURL = data.Play
	}
	if mediaURL == "" {
		mediaURL = data.WMPlay
	}
	if mediaURL == "" {
		return Downloaded{}, fmt.Errorf("%w: TikTok fallback returned no video URL", ErrNoMedia)
	}

	path := filepath.Join(dir, "tiktok-fallback.mp4")
	if err := d.downloadFile(ctx, mediaURL, path, d.cfg.MaxFileSize); err != nil {
		return Downloaded{}, err
	}
	if err := d.validate(path); err != nil {
		return Downloaded{}, err
	}

	width, height, duration, err := probeVideo(ctx, path)
	if err != nil {
		return Downloaded{}, err
	}
	if duration == 0 {
		duration = data.Duration
	}
	if d.cfg.MaxDuration > 0 && duration > d.cfg.MaxDuration {
		return Downloaded{}, fmt.Errorf("%w: %d seconds", ErrTooLong, duration)
	}

	return Downloaded{Kind: KindVideo, VideoPath: path, Width: width, Height: height, Duration: duration}, nil
}

func (d *CLIDownloader) fetchTikTokFallback(ctx context.Context, targetURL string) (*tikwmResponse, error) {
	endpoint, err := url.Parse(d.cfg.TikTokFallbackURL)
	if err != nil {
		return nil, fmt.Errorf("TikTok fallback URL: %w", err)
	}
	query := endpoint.Query()
	query.Set("url", targetURL)
	query.Set("hd", "1")
	endpoint.RawQuery = query.Encode()

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if err := sleepContext(ctx, 1500*time.Millisecond); err != nil {
				return nil, lastErr
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
		req.Header.Set("Accept", "application/json")

		resp, err := d.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("TikTok fallback: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("TikTok fallback: %w", readErr)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("TikTok fallback: HTTP %d", resp.StatusCode)
		}

		var payload tikwmResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("TikTok fallback: %w", err)
		}
		if payload.Code == 0 {
			if len(payload.Data.Images) == 0 && payload.Data.Play == "" &&
				payload.Data.HDPlay == "" && payload.Data.WMPlay == "" {
				return nil, fmt.Errorf("%w: TikTok fallback returned no media", ErrNoMedia)
			}
			return &payload, nil
		}

		lastErr = fmt.Errorf("TikTok fallback: %s", payload.Msg)
		if !strings.Contains(strings.ToLower(payload.Msg), "limit") {
			return nil, lastErr
		}
	}

	return nil, lastErr
}

func (d *CLIDownloader) downloadFile(ctx context.Context, rawURL, path string, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Referer", "https://www.tiktok.com/")

	client := *d.httpClient
	client.Timeout = 10 * time.Minute

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("downloading TikTok media: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading TikTok media: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return fmt.Errorf("%w: %d bytes", ErrTooLarge, resp.ContentLength)
	}

	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("creating media file: %w", err)
	}

	written, copyErr := io.Copy(file, io.LimitReader(resp.Body, limit+1))
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(path)
		return fmt.Errorf("downloading TikTok media: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return fmt.Errorf("writing media file: %w", closeErr)
	}
	if written > limit {
		_ = os.Remove(path)
		return fmt.Errorf("%w: %d bytes", ErrTooLarge, written)
	}
	if written == 0 {
		_ = os.Remove(path)
		return fmt.Errorf("%w: empty media file", ErrNoMedia)
	}

	return nil
}

// runWithRetries запускает CLI и повторяет попытку при временных сетевых сбоях.
// Каждая попытка имеет свой потолок: иначе один зависший процесс съедает весь
// общий таймаут задания, и ретраи вообще не успевают запуститься.
func (d *CLIDownloader) runWithRetries(ctx context.Context, bin string, args []string) error {
	attempts := d.cfg.Retries + 1
	var err error

	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt > 0 {
			if waitErr := sleepContext(ctx, retryDelay(attempt)); waitErr != nil {
				return waitErr
			}
			log.Printf("media: %s, повтор %d/%d после ошибки: %v", filepath.Base(bin), attempt, d.cfg.Retries, err)
		}

		attemptCtx, cancel := context.WithTimeout(ctx, d.cfg.AttemptTimeout)
		runErr := runCommand(attemptCtx, bin, args)
		// exec.CommandContext при убийстве по дедлайну возвращает «signal: killed»,
		// а не ctx.Err(). Приводим к DeadlineExceeded, чтобы ретрай и fallback
		// распознали именно таймаут попытки.
		if ctx.Err() == nil && errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			runErr = fmt.Errorf("%s: %w: попытка дольше %s", bin, context.DeadlineExceeded, d.cfg.AttemptTimeout)
		}
		cancel()

		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = runErr
		if err == nil || !isTransientError(err) {
			return err
		}
	}

	return err
}

// retryDelay — экспоненциальная пауза: 1s, 2s, 4s... с потолком 15s.
func retryDelay(attempt int) time.Duration {
	delay := time.Second << uint(attempt-1)
	if delay > 15*time.Second {
		delay = 15 * time.Second
	}
	return delay
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// isTransientError отличает сетевые сбои от постоянных ошибок (удалённое видео,
// блокировка по IP, неподдерживаемая ссылка и т.п.).
func isTransientError(err error) bool {
	if err == nil {
		return false
	}
	// DeadlineExceeded здесь — таймаут отдельной попытки, а не всего задания:
	// общий дедлайн проверяется в runWithRetries до запуска следующей попытки.
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, ErrTooLarge) || errors.Is(err, ErrTooLong) ||
		errors.Is(err, ErrNoMedia) || errors.Is(err, ErrUnsupported) ||
		errors.Is(err, ErrUnavailable) {
		return false
	}

	msg := strings.ToLower(err.Error())
	for _, permanent := range []string{
		"ip address is blocked",
		"video unavailable",
		"not available",
		"private video",
		"this video is private",
		"unsupported url",
		"no video formats found",
		"sign in",
		"login required",
		"age-restricted",
		"http error 403",
		"http error 404",
	} {
		if strings.Contains(msg, permanent) {
			return false
		}
	}

	for _, transient := range []string{
		"connection reset",
		"connection refused",
		"connection aborted",
		"broken pipe",
		"no route to host",
		"network is unreachable",
		"temporary failure in name resolution",
		"i/o timeout",
		"timed out",
		"timeout",
		"tls handshake",
		"ssl",
		"unexpected eof",
		"eof occurred",
		"http error 429",
		"http error 500",
		"http error 502",
		"http error 503",
		"http error 504",
		"unable to download webpage",
		"failed to perform",
		"remote end closed connection",
	} {
		if strings.Contains(msg, transient) {
			return true
		}
	}

	return false
}

func runCommand(ctx context.Context, bin string, args []string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = 5 * time.Second

	var stderr strings.Builder
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		tail := strings.TrimSpace(stderr.String())
		if len(tail) > maxCommandTail {
			tail = tail[len(tail)-maxCommandTail:]
		}
		if tail == "" {
			return fmt.Errorf("%s: %w", bin, err)
		}
		return fmt.Errorf("%s: %w: %s", bin, err, tail)
	}

	return nil
}

func collectFiles(dir string, extensions map[string]bool) []string {
	var files []string

	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if extensions[strings.ToLower(filepath.Ext(path))] {
			files = append(files, path)
		}
		return nil
	})

	return files
}

func pickLargest(files []string) string {
	largest := files[0]
	var largestSize int64

	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if info.Size() > largestSize {
			largest = path
			largestSize = info.Size()
		}
	}

	return largest
}

type ffprobeResult struct {
	Streams []struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

// probeVideo читает размеры и длительность. Без ffprobe размеры просто остаются нулями.
func probeVideo(ctx context.Context, path string) (int, int, int, error) {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height:format=duration",
		"-of", "json",
		path,
	)
	cmd.WaitDelay = 5 * time.Second

	output, err := cmd.Output()
	if err != nil {
		return 0, 0, 0, nil
	}

	var result ffprobeResult
	if err := json.Unmarshal(output, &result); err != nil {
		return 0, 0, 0, nil
	}

	width, height := 0, 0
	if len(result.Streams) > 0 {
		width = result.Streams[0].Width
		height = result.Streams[0].Height
	}

	duration := 0
	if seconds, err := strconv.ParseFloat(result.Format.Duration, 64); err == nil {
		duration = int(seconds)
	}

	return width, height, duration, nil
}
