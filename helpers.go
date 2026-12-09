package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"

	"time"

	"github.com/go-resty/resty/v2"
	"golang.org/x/sync/singleflight"

	"github.com/patrickmn/go-cache"

	_ "golang.org/x/image/webp"

	"github.com/PuerkitoBio/goquery"
	"github.com/nfnt/resize"
	"github.com/rs/zerolog/log"
	"github.com/vincent-petithory/dataurl"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

const (
	openGraphFetchTimeout    = 5 * time.Second
	openGraphPageMaxBytes    = 2 * 1024 * 1024   // 2MB
	fetchImageMaxBytes       = 16 * 1024 * 1024  // 16MB
	fetchVideoMaxBytes       = 100 * 1024 * 1024 // 100MB
	fetchAudioMaxBytes       = 16 * 1024 * 1024  // 16MB
	fetchDocumentMaxBytes    = 100 * 1024 * 1024 // 100MB
	openGraphImageMaxBytes   = 10 * 1024 * 1024  // 10MB
	openGraphThumbnailWidth  = 192
	openGraphThumbnailHeight = 192
	openGraphHQThumbnailDim  = 600
	openGraphJpegQuality     = 80
	openGraphMaxImageDim     = 4000 // Max width or height for Open Graph images
	openGraphUserFetchLimit  = 20   // Limit concurrent Open Graph fetches per user

	// Teto do backoff exponencial de webhooks: evita esperas de horas quando
	// retrycount/delay estão altos e o receptor segue fora do ar.
	webhookRetryMaxDelay = 5 * time.Minute

	// WebP RIFF container constants
	riffHeaderSize  = 12 // "RIFF" + size (4) + "WEBP"
	chunkHeaderSize = 8  // tag (4) + size (4)
	riffSizeOffset  = 4  // Offset to RIFF size field

	// VP8X extended header chunk layout (10-byte payload)
	vp8xChunkSize    = chunkHeaderSize + 10
	vp8xPayloadSize  = 10
	vp8xFlagsOffset  = chunkHeaderSize     // Byte 0 of payload: feature flags
	vp8xWidthOffset  = chunkHeaderSize + 4 // Bytes 4-6: canvas width - 1 (24-bit LE)
	vp8xHeightOffset = chunkHeaderSize + 7 // Bytes 7-9: canvas height - 1 (24-bit LE)

	// VP8X feature flags
	vp8xFlagEXIF byte = 0x08
)

type WebhookFileErrorPayload struct {
	URL          string                 `json:"url"`
	Payload      map[string]interface{} `json:"payload"`
	UserID       string                 `json:"userID"`
	FilePath     string                 `json:"filePath"`
	AttemptTime  time.Time              `json:"attemptTime"`
	ErrorMessage string                 `json:"errorMessage"`
}

type WebhookErrorPayload struct {
	URL          string                 `json:"url"`
	Payload      map[string]interface{} `json:"payload"`
	UserID       string                 `json:"userID"`
	AttemptTime  time.Time              `json:"attemptTime"`
	ErrorMessage string                 `json:"errorMessage"`
}

// stringMapToInterface converte payload form (string->string) para o formato
// da DLQ sem duplicar lógica nos callers.
func stringMapToInterface(m map[string]string) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

type openGraphResult struct {
	Title       string
	Description string
	ImageData   []byte
	HQImageData []byte
	HQWidth     uint32
	HQHeight    uint32
}

type UserSemaphoreManager struct {
	pools sync.Map
}

func NewUserSemaphoreManager() *UserSemaphoreManager {
	return &UserSemaphoreManager{}
}

func (usm *UserSemaphoreManager) ForUser(userID string) chan struct{} {
	// LoadOrStore provides an atomic way to get or create a semaphore.
	pool, _ := usm.pools.LoadOrStore(userID, make(chan struct{}, openGraphUserFetchLimit))
	return pool.(chan struct{})
}

var (
	urlRegex = regexp.MustCompile(`https?://[^\s"']*[^\"'\s\.,!?()[\]{}]`)

	userSemaphoreManager = NewUserSemaphoreManager()

	openGraphGroup singleflight.Group

	openGraphCache = cache.New(5*time.Minute, 10*time.Minute) // Cache Open Graph data for 5 minutes, cleanup every 10 minutes

)

func Find(slice []string, val string) bool {
	for _, item := range slice {
		if item == val {
			return true
		}
	}
	return false
}

func isHTTPURL(input string) bool {
	parsed, err := url.ParseRequestURI(input)
	if err != nil {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	return parsed.Host != ""
}
func fetchURLBytes(ctx context.Context, resourceURL string, limit int64) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", resourceURL, nil)
	if err != nil {
		return nil, "", err
	}

	req.Header.Set("User-Agent", "WhatsApp/2.23.20.0")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/webp,*/*;q=0.8")
	req.Header.Set("Accept-Language", "pt-BR,pt;q=0.9,en;q=0.8")

	resp, err := globalHTTPClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("unexpected status code %d", resp.StatusCode)
	}

	var data []byte
	if limit <= 0 {
		data, err = io.ReadAll(resp.Body)
	} else {
		lr := io.LimitReader(resp.Body, limit+1)
		data, err = io.ReadAll(lr)
		if err == nil && int64(len(data)) > limit {
			return nil, "", fmt.Errorf("response exceeds allowed size (%d bytes)", limit)
		}
	}
	if err != nil {
		return nil, "", err
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}

	return data, contentType, nil
}

func getOpenGraphData(ctx context.Context, urlStr string, userID string) openGraphResult {
	if cachedData, found := openGraphCache.Get(urlStr); found {
		if data, ok := cachedData.(openGraphResult); ok {
			log.Debug().Str("url", urlStr).Msg("Open Graph data fetched from cache")
			return data
		}
	}

	v, err, _ := openGraphGroup.Do(urlStr, func() (res any, err error) {
		ctx, cancel := context.WithTimeout(ctx, openGraphFetchTimeout)
		defer cancel()

		userPool := userSemaphoreManager.ForUser(userID)
		select {
		case userPool <- struct{}{}:
			defer func() { <-userPool }()
		case <-ctx.Done():
			log.Warn().Str("url", urlStr).Msg("Open Graph data fetch timed out while waiting for a worker")
			return nil, ctx.Err()
		}

		defer func() {
			if r := recover(); r != nil {
				stack := debug.Stack()
				log.Error().
					Interface("panic_info", r).
					Str("url", urlStr).
					Bytes("stack", stack).
					Msg("Panic recovered while fetching Open Graph data")
				err = fmt.Errorf("panic: %v", r)
			}
		}()

		result := fetchOpenGraphData(ctx, urlStr)

		openGraphCache.Set(urlStr, result, cache.DefaultExpiration)

		return result, nil
	})

	if err != nil {
		log.Error().Err(err).Str("url", urlStr).Msg("Error fetching Open Graph data via singleflight")
		return openGraphResult{}
	}

	if v == nil {
		return openGraphResult{}
	}

	return v.(openGraphResult)
}

// Update entry in User map
func updateUserInfo(values interface{}, field string, value string) interface{} {
	log.Debug().Str("field", field).Str("value", value).Msg("User info updated")
	values.(Values).m[field] = value
	return values
}

// doHookPost executa UMA tentativa de POST do webhook (sem retry).
// Compartilhado entre callHook (loop com backoff) e o worker do outbox.
func doHookPost(client *resty.Client, myurl string, payload map[string]string, userID string) error {
	return doHookPostWithTimeout(client, myurl, payload, userID, 0)
}

// doHookPostWithTimeout é a variante com deadline própria. O worker do outbox
// usa timeout menor que o do caminho ao vivo (OUTBOX_HTTP_TIMEOUT_SECONDS)
// para que um receptor lento não prenda o lote. timeout<=0 usa o do client.
func doHookPostWithTimeout(client *resty.Client, myurl string, payload map[string]string, userID string, timeout time.Duration) error {
	var body interface{} = payload

	format := os.Getenv("WEBHOOK_FORMAT")

	var req *resty.Request
	if format == "json" {
		if jsonStr, ok := payload["jsonData"]; ok {
			var postmap map[string]interface{}

			if err := json.Unmarshal([]byte(jsonStr), &postmap); err == nil {
				if instanceName, ok := payload["instanceName"]; ok {
					postmap["instanceName"] = instanceName
				}
				postmap["userID"] = userID
				body = postmap
			}
		}

		req = client.R().SetHeader("Content-Type", "application/json").SetBody(body)

	} else {

		req = client.R().SetFormData(payload)
	}

	if timeout > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		req.SetContext(ctx)
	}

	resp, postErr := req.Post(myurl)
	if postErr != nil {
		return postErr
	}

	if resp.StatusCode() < 200 || resp.StatusCode() >= 300 {
		return fmt.Errorf("unexpected status code: %d. Body: %s", resp.StatusCode(), string(resp.Body()))
	}

	return nil
}

// webhook for regular messages.
//
// O slot do semáforo por usuário é adquirido aqui e LIBERADO durante os
// sleeps de backoff (readquirido antes da próxima tentativa). Segurar o slot
// por todo o backoff (até ~12min com receptor morto, retrycount=5/delay=30s)
// esgotava os 20 slots em rajadas de grupo e jogava tudo para shed. O POST em
// si continua limitado a webhookMaxInflightPerUser concorrentes por usuário.
func callHook(myurl string, payload map[string]string, userID string) {
	log.Info().Str("url", myurl).Str("userID", userID).Msg("Sending POST to client with retry logic")

	client := clientManager.GetHTTPClient(userID)
	if client == nil {
		// Sessão desconectada/limpa no meio do caminho: sem cliente HTTP não há
		// como entregar agora. Persiste no outbox (retry quando reconectar).
		lastError := fmt.Errorf("no HTTP client for user (session disconnected?)")
		deliveryStats.webhookFailed.Add(1)
		log.Error().Str("url", myurl).Str("userID", userID).Msg("Webhook sem HTTP client, persistindo no outbox...")
		legacy := WebhookErrorPayload{
			URL:          myurl,
			Payload:      stringMapToInterface(payload),
			UserID:       userID,
			AttemptTime:  time.Now(),
			ErrorMessage: lastError.Error(),
		}
		if outboxDB != nil {
			if err := enqueueOutbox(outboxDB, userID, myurl, payload, lastError.Error()); err == nil {
				return
			} else {
				log.Error().Err(err).Str("userID", userID).Msg("Outbox indisponível, caindo para DLQ legada...")
			}
		}
		preserveDLQ("data", func() error {
			return PublishDataErrorToQueue(legacy)
		}, userID, legacy)
		return
	}

	// Retry settings. Um valor <= 0 faria o loop abaixo nunca executar e o
	// evento seria descartado sem POST/outbox/DLQ.
	maxRetries := 1
	if *webhookRetryEnabled {
		maxRetries = *webhookRetryCount
		if maxRetries < 1 {
			maxRetries = 1
		}
	}

	// Adquire o slot SÓ para a duração dos POSTs; backoffs dormem sem slot.
	release, ok := webhookAcquireTimeout(userID, webhookAcquireTimeoutSeconds*time.Second)
	if !ok {
		reason := "semáforo de webhook cheio (receptor lento?)"
		if shutdownStarted() {
			reason = "shutdown em andamento"
		}
		shedToDLQ(myurl, payload, userID, reason)
		return
	}

	var lastError error

	// Starts the retry loop.
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			// Libera o slot durante o backoff para não travar a rajada;
			// readquire antes da próxima tentativa.
			release()
			release = nil

			backoffFactor := 1 << uint(attempt-1)

			// Calculate the final delay.
			delayDuration := time.Duration(*webhookRetryDelaySeconds) * time.Second * time.Duration(backoffFactor)
			if delayDuration > webhookRetryMaxDelay {
				delayDuration = webhookRetryMaxDelay
			}

			log.Warn().
				Int("attempt", attempt+1).
				Str("url", myurl).
				Dur("delay", delayDuration).
				Msg("Retrying webhook request with exponential backoff...")

			// Sleep interrompível: se o shutdown começar no meio do backoff,
			// escoa para DLQ em vez de ser morto sem destino.
			if !sleepOrShutdown(delayDuration) {
				lastError = fmt.Errorf("shutdown durante backoff do webhook (tentativa %d de %d): %w", attempt+1, maxRetries, lastError)
				break
			}

			var reacquired bool
			release, reacquired = webhookAcquireTimeout(userID, webhookAcquireTimeoutSeconds*time.Second)
			if !reacquired {
				lastError = fmt.Errorf("semáforo cheio ao readquirir slot (tentativa %d de %d): %w", attempt+1, maxRetries, lastError)
				release = nil
				break
			}
		}

		postErr := doHookPost(client, myurl, payload, userID)

		lastError = postErr

		if postErr != nil {
			log.Error().Err(postErr).Int("attempt", attempt+1).Str("url", myurl).Msg("Webhook failed")

			if !*webhookRetryEnabled {
				break
			}
			continue
		}

		log.Info().Str("url", myurl).Msg("Webhook call successful")
		deliveryStats.webhookSent.Add(1)
		if release != nil {
			release()
			release = nil
		}
		return
	}

	if release != nil {
		release()
	}

	if lastError != nil {
		deliveryStats.webhookFailed.Add(1)
		log.Error().Str("url", myurl).Msg("Webhook permanently failed after all retries. Persisting to outbox...")

		errorPayload := WebhookErrorPayload{
			URL:          myurl,
			Payload:      stringMapToInterface(payload),
			UserID:       userID,
			AttemptTime:  time.Now(),
			ErrorMessage: lastError.Error(),
		}

		// Destino durável: outbox (DB) com retry contínuo pelo worker.
		// Se o DB estiver fora, cai no caminho legado (DLQ Rabbit -> spool em disco).
		persistFailedWebhook(userID, myurl, payload, lastError.Error(), errorPayload)
	}
}

// webhook for messages with file attachments
func callHookFile(myurl string, payload map[string]string, userID string, file string) error {
	log.Info().Str("file", file).Str("url", myurl).Msg("Sending POST with retry logic")

	client := clientManager.GetHTTPClient(userID)
	if client == nil {
		lastError := fmt.Errorf("no HTTP client for user (session disconnected?)")
		deliveryStats.webhookFailed.Add(1)
		log.Error().Str("url", myurl).Str("userID", userID).Msg("File webhook sem HTTP client, enviando para DLQ...")
		finalPayload := make(map[string]string, len(payload)+1)
		for k, v := range payload {
			finalPayload[k] = v
		}
		finalPayload["file"] = file
		preserveDLQ("file", func() error {
			return PublishFileErrorToQueue(WebhookFileErrorPayload{
				URL:          myurl,
				Payload:      stringMapToInterface(finalPayload),
				UserID:       userID,
				FilePath:     file,
				AttemptTime:  time.Now(),
				ErrorMessage: lastError.Error(),
			})
		}, userID, WebhookFileErrorPayload{
			URL:          myurl,
			Payload:      stringMapToInterface(finalPayload),
			UserID:       userID,
			FilePath:     file,
			AttemptTime:  time.Now(),
			ErrorMessage: lastError.Error(),
		})
		return fmt.Errorf("webhook failed permanently: %w", lastError)
	}

	maxRetries := 1
	if *webhookRetryEnabled {
		maxRetries = *webhookRetryCount
		if maxRetries < 1 {
			maxRetries = 1
		}
	}

	var lastError error

	// Slot adquirido aqui e liberado durante os backoffs (ver callHook):
	// o POST de arquivo também não pode segurar vaga dormindo.
	release, ok := webhookAcquireTimeout(userID, webhookAcquireTimeoutSeconds*time.Second)
	if !ok {
		lastError = fmt.Errorf("semáforo de webhook cheio (receptor lento?)")
		if shutdownStarted() {
			lastError = fmt.Errorf("shutdown em andamento")
		}
		deliveryStats.webhookFailed.Add(1)
		log.Error().Str("url", myurl).Str("userID", userID).Msg("File webhook sem slot, enviando para DLQ...")
		finalPayload := make(map[string]string, len(payload)+1)
		for k, v := range payload {
			finalPayload[k] = v
		}
		finalPayload["file"] = file
		preserveDLQ("file", func() error {
			return PublishFileErrorToQueue(WebhookFileErrorPayload{
				URL:          myurl,
				Payload:      stringMapToInterface(finalPayload),
				UserID:       userID,
				FilePath:     file,
				AttemptTime:  time.Now(),
				ErrorMessage: lastError.Error(),
			})
		}, userID, WebhookFileErrorPayload{
			URL:          myurl,
			Payload:      stringMapToInterface(finalPayload),
			UserID:       userID,
			FilePath:     file,
			AttemptTime:  time.Now(),
			ErrorMessage: lastError.Error(),
		})
		return fmt.Errorf("webhook failed permanently: %w", lastError)
	}

	finalPayload := make(map[string]string)
	for k, v := range payload {
		finalPayload[k] = v
	}
	finalPayload["file"] = file

	// 2. Loop Retry
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			// Libera o slot durante o backoff; readquire antes de retentar.
			release()
			release = nil

			backoffFactor := 1 << uint(attempt-1)

			delayDuration := time.Duration(*webhookRetryDelaySeconds) * time.Second * time.Duration(backoffFactor)
			if delayDuration > webhookRetryMaxDelay {
				delayDuration = webhookRetryMaxDelay
			}

			log.Warn().
				Int("attempt", attempt+1).
				Str("url", myurl).
				Dur("delay", delayDuration).
				Msg("Retrying file webhook request with exponential backoff...")

			// Sleep interrompível: se o shutdown começar no meio do backoff,
			// escoa para DLQ em vez de ser morto sem destino.
			if !sleepOrShutdown(delayDuration) {
				lastError = fmt.Errorf("shutdown durante backoff do file webhook (tentativa %d de %d): %w", attempt+1, maxRetries, lastError)
				break
			}

			var reacquired bool
			release, reacquired = webhookAcquireTimeout(userID, webhookAcquireTimeoutSeconds*time.Second)
			if !reacquired {
				lastError = fmt.Errorf("semáforo cheio ao readquirir slot (tentativa %d de %d): %w", attempt+1, maxRetries, lastError)
				release = nil
				break
			}
		}

		var req *resty.Request

		req = client.R().
			SetFiles(map[string]string{
				"file": file,
			}).
			SetFormData(finalPayload)

		resp, postErr := req.Post(myurl)

		lastError = postErr

		if postErr != nil {
			log.Error().Err(postErr).Int("attempt", attempt+1).Str("url", myurl).Msg("File webhook failed due to network/IO error")
			continue
		}

		if resp.StatusCode() < 200 || resp.StatusCode() >= 300 {
			lastError = fmt.Errorf("unexpected status code: %d. Body: %s", resp.StatusCode(), string(resp.Body()))
			log.Error().
				Int("status", resp.StatusCode()).
				Int("attempt", attempt+1).
				Str("url", myurl).
				Msg("File webhook failed due to non-2xx status code")

			if !*webhookRetryEnabled {
				break
			}
			continue
		}

		log.Info().Int("status", resp.StatusCode()).Str("url", myurl).Msg("File webhook call successful")
		deliveryStats.webhookSent.Add(1)
		if release != nil {
			release()
			release = nil
		}
		return nil
	}

	if release != nil {
		release()
	}

	if lastError != nil {
		deliveryStats.webhookFailed.Add(1)
		log.Error().Str("url", myurl).Msg("File webhook permanently failed after all retries. Sending to error queue...")

		errorPayloadMap := make(map[string]interface{})
		for k, v := range finalPayload {
			errorPayloadMap[k] = v
		}

		errorPayload := WebhookFileErrorPayload{
			URL:          myurl,
			Payload:      errorPayloadMap,
			UserID:       userID,
			FilePath:     file,
			AttemptTime:  time.Now(),
			ErrorMessage: lastError.Error(),
		}

		// Se o Rabbit estiver fora, o payload é preservado em disco
		// (dbdata/webhook_errors) em vez de descartado silenciosamente.
		preserveDLQ("file", func() error { return PublishFileErrorToQueue(errorPayload) }, userID, errorPayload)

		return fmt.Errorf("webhook failed permanently: %w", lastError)
	}

	return nil
}

func (s *server) respondWithJSON(w http.ResponseWriter, statusCode int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	if err := enc.Encode(payload); err != nil {
		log.Error().Err(err).Msg("Failed to encode JSON response")
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(statusCode)
	if _, err := w.Write(buf.Bytes()); err != nil {
		log.Error().Err(err).Msg("Failed to write response body")
	}
}

func extractFirstURL(text string) string {
	match := urlRegex.FindString(text)
	if match == "" {
		return ""
	}

	return match
}
func fetchOpenGraphData(ctx context.Context, urlStr string) openGraphResult {
	pageData, _, err := fetchURLBytes(ctx, urlStr, openGraphPageMaxBytes)
	if err != nil {
		log.Warn().Err(err).Str("url", urlStr).Msg("Failed to fetch URL for Open Graph data")
		return openGraphResult{}
	}

	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(pageData))
	if err != nil {
		log.Warn().Err(err).Str("url", urlStr).Msg("Failed to parse HTML for Open Graph data")
		return openGraphResult{}
	}

	title := doc.Find(`meta[property="og:title"]`).AttrOr("content", "")
	if title == "" {
		title = strings.TrimSpace(doc.Find("title").Text())
	}

	description := doc.Find(`meta[property="og:description"]`).AttrOr("content", "")
	if description == "" {
		description = doc.Find(`meta[name="description"]`).AttrOr("content", "")
	}

	var imageURLStr string
	selectors := []struct {
		selector string
		attr     string
	}{
		{`meta[property="og:image"]`, "content"},
		{`meta[property="twitter:image"]`, "content"},
		{`link[rel="apple-touch-icon"]`, "href"},
		{`link[rel="icon"]`, "href"},
	}

	for _, s := range selectors {
		imageURLStr, _ = doc.Find(s.selector).Attr(s.attr)
		if imageURLStr != "" {
			break
		}
	}

	result := openGraphResult{Title: title, Description: description}

	pageURL, err := url.Parse(urlStr)
	if err != nil {
		log.Warn().Err(err).Str("url", urlStr).Msg("Failed to parse page URL for resolving image URL")
		return result
	}

	fetchOpenGraphImage(ctx, pageURL, imageURLStr, &result)
	return result
}

func fetchOpenGraphImage(ctx context.Context, pageURL *url.URL, imageURLStr string, result *openGraphResult) {
	if imageURLStr == "" {
		return
	}

	imageURL, err := url.Parse(imageURLStr)
	if err != nil {
		log.Warn().Err(err).Str("imageURL", imageURLStr).Msg("Failed to parse Open Graph image URL")
		return
	}

	resolvedImageURL := pageURL.ResolveReference(imageURL).String()
	imgBytes, _, err := fetchURLBytes(ctx, resolvedImageURL, openGraphImageMaxBytes)
	if err != nil {
		log.Warn().Err(err).Str("imageURL", resolvedImageURL).Msg("Failed to fetch Open Graph image")
		return
	}

	imgConfig, _, err := image.DecodeConfig(bytes.NewReader(imgBytes))
	if err != nil {
		log.Warn().Err(err).Str("imageURL", resolvedImageURL).Msg("Failed to decode Open Graph image config")
		return
	}

	if imgConfig.Width > openGraphMaxImageDim || imgConfig.Height > openGraphMaxImageDim {
		log.Warn().
			Int("width", imgConfig.Width).
			Int("height", imgConfig.Height).
			Str("imageURL", resolvedImageURL).
			Msg("Open Graph image dimensions too large")
		return
	}

	img, _, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		log.Warn().Err(err).Str("imageURL", resolvedImageURL).Msg("Failed to decode Open Graph image")
		return
	}

	bounds := img.Bounds()
	hqThumb := resize.Thumbnail(openGraphHQThumbnailDim, openGraphHQThumbnailDim, img, resize.Lanczos3)

	result.HQImageData = encodeJPEGThumbnail(hqThumb)
	result.HQWidth = uint32(bounds.Dx())
	result.HQHeight = uint32(bounds.Dy())

	result.ImageData = encodeJPEGThumbnail(resize.Thumbnail(openGraphThumbnailWidth, openGraphThumbnailHeight, hqThumb, resize.Lanczos3))
}

func encodeJPEGThumbnail(img image.Image) []byte {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: openGraphJpegQuality}); err != nil {
		log.Warn().Err(err).Msg("Failed to encode thumbnail to JPEG")
		return nil
	}
	return buf.Bytes()
}

func runFFmpegConversion(input []byte, inputExt string, ffmpegArgs func(inPath, outPath string) []string, errMsg string) ([]byte, error) {
	return runFFmpegConversionTo(input, inputExt, ".webp", ffmpegArgs, errMsg)
}

func runFFmpegConversionTo(input []byte, inputExt, outputExt string, ffmpegArgs func(inPath, outPath string) []string, errMsg string) ([]byte, error) {
	inFile, err := os.CreateTemp("", "ffmpeg-input-*"+inputExt)
	if err != nil {
		return nil, err
	}
	defer os.Remove(inFile.Name())
	defer inFile.Close()

	if _, err := inFile.Write(input); err != nil {
		return nil, err
	}

	outFile, err := os.CreateTemp("", "ffmpeg-output-*"+outputExt)
	if err != nil {
		return nil, err
	}
	outPath := outFile.Name()
	outFile.Close()
	defer os.Remove(outPath)

	args := ffmpegArgs(inFile.Name(), outPath)
	cmd := exec.Command("ffmpeg", args...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		log.Error().Err(err).Str("stderr", stderr.String()).Msg(errMsg)
		return nil, err
	}

	return os.ReadFile(outPath)
}

func convertVideoStickerToWebP(input []byte) ([]byte, error) {
	return runFFmpegConversion(input, ".mp4", func(inPath, outPath string) []string {
		return []string{
			"-y",
			"-t", "10",
			"-i", inPath,
			"-vf", "fps=15,scale=512:512",
			"-loop", "0",
			"-an",
			"-vsync", "0",
			"-fs", "1000000",
			"-c:v", "libwebp",
			"-qscale:v", "10",
			outPath,
		}
	}, "ffmpeg failed converting video sticker")
}

func convertImageToWebP(input []byte) ([]byte, error) {
	return runFFmpegConversion(input, ".img", func(inPath, outPath string) []string {
		return []string{
			"-y",
			"-i", inPath,
			"-vf", "scale=512:512",
			"-c:v", "libwebp",
			"-lossless", "1",
			outPath,
		}
	}, "ffmpeg failed converting image sticker")
}

// audioStickerMime is the audio format WhatsApp uses for audio stickers.
const audioStickerMime = "audio/ogg; codecs=opus"

// convertAudioToOggOpus converts audio data of any format to OGG/Opus.
func convertAudioToOggOpus(input []byte, inputExt string) ([]byte, error) {
	if inputExt == "" {
		inputExt = ".audio"
	}
	return runFFmpegConversionTo(input, inputExt, ".ogg", func(inPath, outPath string) []string {
		return []string{
			"-y",
			"-i", inPath,
			"-vn",
			"-c:a", "libopus",
			"-b:a", "32k",
			"-f", "ogg",
			outPath,
		}
	}, "ffmpeg failed converting audio sticker")
}

func audioExtensionForMime(mime string) string {
	m := strings.ToLower(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]))
	switch m {
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return ".m4a"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/webm":
		return ".webm"
	case "audio/aac":
		return ".aac"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	}
	return ".audio"
}

// isOpusOggMime reports whether the mime type already is OGG/Opus.
func isOpusOggMime(mime string) bool {
	m := strings.ToLower(mime)
	return strings.Contains(m, "ogg") && strings.Contains(m, "opus")
}

// resolveAudioStickerData decodes or fetches the audio part of an audio sticker
// and converts it to OGG/Opus when needed.
func resolveAudioStickerData(ctx context.Context, audio, mimeHint string) ([]byte, string, error) {
	var filedata []byte
	var mimeType string

	switch {
	case strings.HasPrefix(audio, "data:"):
		dataURL, err := dataurl.DecodeString(audio)
		if err != nil {
			return nil, "", errors.New("could not decode base64 encoded audio from payload")
		}
		filedata = dataURL.Data
		mimeType = dataURL.MediaType.ContentType()

	case isHTTPURL(audio):
		data, ct, err := fetchURLBytes(ctx, audio, fetchAudioMaxBytes)
		if err != nil {
			return nil, "", fmt.Errorf("failed to fetch audio from url: %v", err)
		}
		filedata = data
		mimeType = ct

	default:
		return nil, "", errors.New("audio data should start with \"data:audio/\" or be a valid HTTP URL")
	}

	if mimeHint != "" {
		mimeType = mimeHint
	}
	if mimeType == "" {
		mimeType = http.DetectContentType(filedata)
	}

	if !strings.HasPrefix(strings.ToLower(mimeType), "audio/") {
		return nil, "", fmt.Errorf("audio sticker data must be an audio file, got mime type %q", mimeType)
	}

	if !isOpusOggMime(mimeType) {
		converted, err := convertAudioToOggOpus(filedata, audioExtensionForMime(mimeType))
		if err != nil {
			return nil, "", fmt.Errorf("failed to convert audio sticker to ogg/opus: %w", err)
		}
		filedata = converted
		mimeType = audioStickerMime
	}

	return filedata, mimeType, nil
}

func processStickerData(stickerData string, mimeOverride string, packID, packName, packPublisher string, emojis []string) ([]byte, string, error) {
	if !strings.HasPrefix(stickerData, "data") {
		return nil, "", fmt.Errorf("data should start with \"data:mime/type;base64,\"")
	}

	dataURL, err := dataurl.DecodeString(stickerData)
	if err != nil {
		return nil, "", fmt.Errorf("could not decode base64 encoded data from payload")
	}

	filedata, mimeType, err := convertToWebPSticker(dataURL.Data, mimeOverride)
	if err != nil {
		return nil, "", err
	}

	if mimeType == "image/webp" {
		filedata = embedStickerEXIF(filedata, packID, packName, packPublisher, emojis)
	}

	return filedata, mimeType, nil
}

func convertToWebPSticker(data []byte, mimeOverride string) ([]byte, string, error) {
	mimeType := http.DetectContentType(data)
	if mimeOverride != "" {
		mimeType = mimeOverride
	}

	switch {
	case strings.HasPrefix(mimeType, "video/"), mimeType == "image/gif":
		converted, err := convertVideoStickerToWebP(data)
		if err != nil {
			return nil, "", fmt.Errorf("failed to convert video/gif sticker to webp: %w", err)
		}
		return converted, "image/webp", nil

	case mimeType == "image/jpeg", mimeType == "image/png", mimeType == "image/jpg":
		converted, err := convertImageToWebP(data)
		if err != nil {
			return nil, "", fmt.Errorf("failed to convert image sticker to webp: %w", err)
		}
		return converted, "image/webp", nil

	default:
		return data, mimeType, nil
	}
}

func embedStickerEXIF(inputWebP []byte, packID, packName, packPublisher string, emojis []string) []byte {
	meta := buildStickerMetadata(packID, packName, packPublisher, emojis)
	if meta == nil {
		return inputWebP
	}

	exifData := buildWhatsAppEXIF(meta)
	out, err := injectWebPEXIF(inputWebP, exifData)
	if err != nil {
		log.Warn().Err(err).Msg("failed to inject EXIF chunk; sending sticker without metadata")
		return inputWebP
	}
	return out
}

func buildStickerMetadata(packID, packName, packPublisher string, emojis []string) map[string]interface{} {
	if packID == "" && packName == "" && packPublisher == "" && len(emojis) == 0 {
		return nil
	}

	meta := make(map[string]interface{})
	if packID != "" {
		meta["sticker-pack-id"] = packID
	}
	if packName != "" {
		meta["sticker-pack-name"] = packName
	}
	if packPublisher != "" {
		meta["sticker-pack-publisher"] = packPublisher
	}
	if len(emojis) > 0 {
		meta["emojis"] = emojis
	}
	return meta
}

func buildWhatsAppEXIF(meta map[string]interface{}) []byte {
	jsonBytes, err := json.Marshal(meta)
	if err != nil {
		return nil
	}

	// WhatsApp sticker EXIF header structure
	header := []byte{
		0x49, 0x49, 0x2A, 0x00, // TIFF little-endian marker
		0x08, 0x00, 0x00, 0x00, // IFD offset
		0x01, 0x00, // Number of directory entries
		0x41, 0x57, // Tag ID (WhatsApp custom)
		0x07, 0x00, // Data type (undefined)
	}
	footer := []byte{0x16, 0x00, 0x00, 0x00} // Next IFD offset

	var buf bytes.Buffer
	buf.Write(header)
	binary.Write(&buf, binary.LittleEndian, uint32(len(jsonBytes)))
	buf.Write(footer)
	buf.Write(jsonBytes)

	return buf.Bytes()
}

func injectWebPEXIF(in []byte, exif []byte) ([]byte, error) {
	if !isValidWebP(in) {
		return nil, fmt.Errorf("not a RIFF WEBP file")
	}

	cfg, _, err := image.DecodeConfig(bytes.NewReader(in))
	if err != nil {
		return nil, fmt.Errorf("failed to decode image config: %w", err)
	}

	chunks, vp8xIndex, err := parseWebPChunks(in)
	if err != nil {
		return nil, err
	}

	chunks = ensureVP8XWithEXIF(chunks, vp8xIndex, cfg.Width, cfg.Height)

	return assembleWebP(chunks, exif), nil
}

func isValidWebP(data []byte) bool {
	return len(data) >= riffHeaderSize &&
		string(data[0:4]) == "RIFF" &&
		string(data[8:12]) == "WEBP"
}

func parseWebPChunks(in []byte) (chunks [][]byte, vp8xIndex int, err error) {
	vp8xIndex = -1
	pos := riffHeaderSize

	for pos+chunkHeaderSize <= len(in) {
		tag := string(in[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(in[pos+4 : pos+8]))
		dataEnd := pos + chunkHeaderSize + size

		if dataEnd > len(in) {
			return nil, -1, fmt.Errorf("truncated webp chunk: %s", tag)
		}

		pad := size & 1
		if tag == "VP8X" && size >= vp8xPayloadSize {
			vp8xIndex = len(chunks)
		}
		if tag != "EXIF" {
			chunk := make([]byte, chunkHeaderSize+size+pad)
			copy(chunk, in[pos:dataEnd])
			if pad == 1 {
				chunk[chunkHeaderSize+size] = 0
			}
			chunks = append(chunks, chunk)
		}
		pos = dataEnd + pad
	}
	return chunks, vp8xIndex, nil
}

func ensureVP8XWithEXIF(chunks [][]byte, vp8xIndex, width, height int) [][]byte {
	if vp8xIndex >= 0 {
		chunks[vp8xIndex][vp8xFlagsOffset] |= vp8xFlagEXIF
		return chunks
	}
	return append([][]byte{createVP8XChunk(width, height)}, chunks...)
}

func createVP8XChunk(width, height int) []byte {
	chunk := make([]byte, vp8xChunkSize)
	copy(chunk[0:4], "VP8X")
	binary.LittleEndian.PutUint32(chunk[4:8], vp8xPayloadSize)
	chunk[vp8xFlagsOffset] = vp8xFlagEXIF
	putUint24LE(chunk[vp8xWidthOffset:], width-1)
	putUint24LE(chunk[vp8xHeightOffset:], height-1)
	return chunk
}

func putUint24LE(b []byte, v int) {
	b[0] = uint8(v)
	b[1] = uint8(v >> 8)
	b[2] = uint8(v >> 16)
}

func assembleWebP(chunks [][]byte, exif []byte) []byte {
	var out bytes.Buffer
	out.WriteString("RIFF")
	out.Write([]byte{0, 0, 0, 0})
	out.WriteString("WEBP")

	for _, c := range chunks {
		out.Write(c)
	}

	writeChunk(&out, "EXIF", exif)

	b := out.Bytes()
	binary.LittleEndian.PutUint32(b[riffSizeOffset:], uint32(len(b)-8))
	return b
}

func writeChunk(buf *bytes.Buffer, tag string, data []byte) {
	buf.WriteString(tag)
	sz := make([]byte, 4)
	binary.LittleEndian.PutUint32(sz, uint32(len(data)))
	buf.Write(sz)
	buf.Write(data)
	if len(data)%2 == 1 {
		buf.WriteByte(0)
	}
}

func parseTime(t interface{}) interface{} {
	if t == nil {
		return nil
	}

	switch v := t.(type) {
	case fmt.Stringer:
		return v.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

func buildContextInfo(
	ctxInfo waE2E.ContextInfo,
	quotedMsg *waE2E.Message,
) *waE2E.ContextInfo {

	hasStanza := ctxInfo.StanzaID != nil
	hasMention := ctxInfo.MentionedJID != nil
	hasForward := ctxInfo.IsForwarded != nil && *ctxInfo.IsForwarded

	if !hasStanza && !hasMention && !hasForward {
		return nil
	}

	ci := &waE2E.ContextInfo{}

	if hasStanza {
		qm := quotedMsg
		if qm == nil {
			qm = &waE2E.Message{Conversation: proto.String("")}
		}
		ci.StanzaID = proto.String(*ctxInfo.StanzaID)
		ci.Participant = proto.String(*ctxInfo.Participant)
		ci.QuotedMessage = qm
	}

	if hasMention {
		ci.MentionedJID = ctxInfo.MentionedJID
	}

	if hasForward {
		ci.IsForwarded = proto.Bool(true)
	}

	return ci
}

// generateJPEGThumbnail redimensiona para wxh e retorna JPEG bytes.
func generateJPEGThumbnail(data []byte, w, h uint) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	m := resize.Thumbnail(w, h, img, resize.Lanczos3)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, m, nil); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// resolveFileData aceita base64 data-URL ou HTTP URL e retorna os bytes + mimeType.
func resolveFileData(ctx context.Context, file, mimeHint, mimePrefix string, maxBytes int64) ([]byte, string, error) {
	var filedata []byte
	var mimeType string

	switch {
	case strings.HasPrefix(file, "data:"):
		dataURL, err := dataurl.DecodeString(file)
		if err != nil {
			return nil, "", errors.New("could not decode base64 encoded data from payload")
		}
		filedata = dataURL.Data
		mimeType = dataURL.MediaType.ContentType()

	case isHTTPURL(file):
		data, ct, err := fetchURLBytes(ctx, file, maxBytes)
		if err != nil {
			return nil, "", fmt.Errorf("failed to fetch file from url: %v", err)
		}
		filedata = data
		mimeType = ct
		if mimePrefix != "" && !strings.HasPrefix(strings.ToLower(mimeType), mimePrefix) {
			// fallback baseado no prefixo esperado
			switch mimePrefix {
			case "image/":
				mimeType = "image/jpeg"
			case "video/":
				mimeType = "video/mp4"
			case "audio/":
				mimeType = "audio/ogg; codecs=opus"
			}
		}

	default:
		return nil, "", fmt.Errorf("file must be a base64 data-URL or HTTP URL")
	}

	if mimeHint != "" {
		mimeType = mimeHint
	}
	if mimeType == "" {
		mimeType = http.DetectContentType(filedata)
	}

	return filedata, mimeType, nil
}
