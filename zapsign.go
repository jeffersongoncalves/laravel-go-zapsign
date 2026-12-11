// Package zapsign is a ZapSign (Brazilian e-signature) REST client for Laravel for Go: documents
// (direct or from templates, sync or async), extra documents, signers, signature placement,
// batch signing and cancellation. It also keeps documents and signers in the database, with queued
// jobs to create and sync them and a webhook route that updates them.
package zapsign

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/httpclient"
	"go.laravel.com/routing"
	"go.laravel.com/schedule"
)

// Object is a JSON object.
type Object = map[string]any

// Config holds the package settings, read from ZAPSIGN_* env vars.
type Config struct {
	Token         string // ZAPSIGN_TOKEN
	URL           string // ZAPSIGN_URL, default https://api.zapsign.com.br (sandbox: https://sandbox.api.zapsign.com.br)
	WebhookSecret string // ZAPSIGN_WEBHOOK_SECRET, sent by ZapSign in WebhookHeader
	WebhookHeader string // ZAPSIGN_WEBHOOK_HEADER, default X-ZapSign-Secret
	// WebhookPath (ZAPSIGN_WEBHOOK_PATH), default zapsign/webhook. The route needs WebhookSecret;
	// an empty path leaves it out.
	WebhookPath string
	// WebhookPruneAfterDays (ZAPSIGN_WEBHOOK_PRUNE_AFTER_DAYS), default 30.
	WebhookPruneAfterDays int
	// RateLimit (ZAPSIGN_RATE_LIMIT_MAX_ATTEMPTS), default 500: requests per minute of the
	// package's jobs, counted in the default cache store. 0 turns it off.
	RateLimit int
	// FilesDisk (ZAPSIGN_FILES_DISK) is where a webhook-signed document's PDF is copied, under
	// FilesDirectory (ZAPSIGN_FILES_DIRECTORY, default zapsign). Empty keeps no copy.
	FilesDisk      string
	FilesDirectory string
	// QueueConnection (ZAPSIGN_QUEUE_CONNECTION) and Queue (ZAPSIGN_QUEUE) are where the package's
	// jobs go; empty for the app's defaults.
	QueueConnection string
	Queue           string
}

// DefaultConfig is the config without env vars.
func DefaultConfig() Config {
	return Config{URL: "https://api.zapsign.com.br", WebhookHeader: "X-ZapSign-Secret", WebhookPath: "zapsign/webhook",
		WebhookPruneAfterDays: 30, RateLimit: 500, FilesDirectory: "zapsign"}
}

// ErrMissingToken is returned when ZAPSIGN_TOKEN is empty.
var ErrMissingToken = errors.New("zapsign: token is not configured (ZAPSIGN_TOKEN)")

// APIError is a non-2xx answer. Message is detail, else message, else error, else a generic
// text with the body. Body is the decoded error body.
type APIError struct {
	Status  int
	Message string
	Body    any
}

func (e *APIError) Error() string { return "zapsign: " + e.Message }

// RateLimitError is HTTP 429; the API allows 500 requests per minute.
type RateLimitError struct {
	RetryAfter int // seconds
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("zapsign: rate limit reached, retry in %ds", e.RetryAfter)
}

// Status is a document status, normalized from ZapSign's English and Portuguese values.
type Status string

const (
	Pending Status = "pending"
	Signed  Status = "signed"
	Refused Status = "refused"
)

// NormalizeStatus maps signed/assinado, refused/recusado/rejected; anything else is Pending.
func NormalizeStatus(status string) Status {
	switch status {
	case "signed", "assinado":
		return Signed
	case "refused", "recusado", "rejected":
		return Refused
	}
	return Pending
}

// ZapSign is the package and the client.
type ZapSign struct {
	configure []func(cfg *Config)
	config    Config
}

// New returns the package. Configure functions run after the env is read.
func New(configure ...func(cfg *Config)) *ZapSign {
	return &ZapSign{configure: configure}
}

// WithConfig returns a client for cfg, without the package's env reading.
func WithConfig(cfg Config) *ZapSign {
	return &ZapSign{config: cfg}
}

// Register reads ZAPSIGN_* and installs the client, the migration and the jobs. With a webhook
// secret it also adds the webhook route (no middleware group, named zapsign.webhook) and the daily
// prune of old calls.
func (z *ZapSign) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := DefaultConfig()
	cfg.Token = env.String("ZAPSIGN_TOKEN", "")
	cfg.URL = env.String("ZAPSIGN_URL", cfg.URL)
	cfg.WebhookSecret = env.String("ZAPSIGN_WEBHOOK_SECRET", "")
	cfg.WebhookHeader = env.String("ZAPSIGN_WEBHOOK_HEADER", cfg.WebhookHeader)
	cfg.WebhookPath = env.String("ZAPSIGN_WEBHOOK_PATH", cfg.WebhookPath)
	cfg.WebhookPruneAfterDays = env.Int("ZAPSIGN_WEBHOOK_PRUNE_AFTER_DAYS", cfg.WebhookPruneAfterDays)
	cfg.RateLimit = env.Int("ZAPSIGN_RATE_LIMIT_MAX_ATTEMPTS", cfg.RateLimit)
	cfg.FilesDisk = env.String("ZAPSIGN_FILES_DISK", "")
	cfg.FilesDirectory = env.String("ZAPSIGN_FILES_DIRECTORY", cfg.FilesDirectory)
	cfg.QueueConnection = env.String("ZAPSIGN_QUEUE_CONNECTION", "")
	cfg.Queue = env.String("ZAPSIGN_QUEUE", "")
	for _, configure := range z.configure {
		configure(&cfg)
	}
	z.config = cfg
	app.Services(z)
	app.Migrations(Migrations...)
	app.Jobs(CreateDocument{}, SyncDocument{}, StoreSignedFile{}, ProcessWebhookCall{})
	if webhook := strings.Trim(cfg.WebhookPath, "/"); cfg.WebhookSecret != "" && webhook != "" {
		app.Bare(func(route *routing.Router, _ *config.Config) {
			route.Post("/"+webhook, z.receive).Name("zapsign.webhook")
		})
		app.Schedule(func(_ context.Context, s *schedule.Schedule) {
			s.Call("zapsign:prune-webhook-calls", func(ctx context.Context) error {
				_, err := PruneWebhookCalls(ctx)
				return err
			}).Daily()
		})
	}
	return nil
}

// From returns the ZapSign installed on ctx's application.
func From(ctx context.Context) *ZapSign {
	return laravel.ServicesOf[*ZapSign](ctx)
}

// Call sends a request under /api/v1 and decodes the JSON answer.
func (z *ZapSign) Call(ctx context.Context, method, path string, query url.Values, body any) (any, error) {
	if z.config.Token == "" {
		return nil, ErrMissingToken
	}
	client := httpclient.BaseURL(strings.TrimRight(z.config.URL, "/") + "/api/v1").
		Token(z.config.Token).AcceptJSON()
	if len(query) > 0 {
		client = client.Query(query)
	}
	if body != nil {
		client = client.JSON(body)
	}
	res, err := client.Send(ctx, method, path)
	if err != nil {
		return nil, err
	}
	if res.Status == 429 {
		retry, err := strconv.Atoi(strings.TrimSpace(res.Header.Get("Retry-After")))
		if err != nil || retry <= 0 {
			retry = 60
		}
		return nil, &RateLimitError{RetryAfter: retry}
	}
	var decoded any
	_ = json.Unmarshal(res.Body, &decoded)
	if res.Failed() {
		message := fmt.Sprintf("ZapSign request failed with status %d: %s", res.Status, res.Body)
		if object, ok := decoded.(Object); ok {
			for _, key := range []string{"detail", "message", "error"} {
				if text, ok := object[key].(string); ok {
					message = text
					break
				}
			}
		}
		return nil, &APIError{Status: res.Status, Message: message, Body: decoded}
	}
	if decoded == nil {
		decoded = Object{}
	}
	return decoded, nil
}

func token(t string) string { return url.PathEscape(t) }

// CreateDocument creates a document from base64_pdf / base64_docx / url_pdf and signers.
func (z *ZapSign) CreateDocument(ctx context.Context, data Object, async bool) (any, error) {
	path := "/docs/"
	if async {
		path = "/docs/async/"
	}
	return z.Call(ctx, "POST", path, nil, data)
}

// CreateDocumentFromTemplate creates a document from a template (template_id and data).
func (z *ZapSign) CreateDocumentFromTemplate(ctx context.Context, data Object, async bool) (any, error) {
	path := "/models/create-doc/"
	if async {
		path = "/models/create-doc/async/"
	}
	return z.Call(ctx, "POST", path, nil, data)
}

// AddExtraDocument attaches another file to a document.
func (z *ZapSign) AddExtraDocument(ctx context.Context, documentToken string, data Object) (any, error) {
	return z.Call(ctx, "POST", "/docs/"+token(documentToken)+"/upload-extra-doc/", nil, data)
}

// Document returns one document.
func (z *ZapSign) Document(ctx context.Context, documentToken string) (any, error) {
	return z.Call(ctx, "GET", "/docs/"+token(documentToken)+"/", nil, nil)
}

// Documents returns one page of documents; filters are added to the query.
func (z *ZapSign) Documents(ctx context.Context, page int, filters url.Values) (any, error) {
	query := url.Values{}
	for key, values := range filters {
		query[key] = values
	}
	query.Set("page", strconv.Itoa(page))
	return z.Call(ctx, "GET", "/docs/", query, nil)
}

// DeleteDocument deletes a document.
func (z *ZapSign) DeleteDocument(ctx context.Context, documentToken string) (any, error) {
	return z.Call(ctx, "DELETE", "/docs/"+token(documentToken)+"/", nil, nil)
}

// CancelDocument refuses (cancels) a document.
func (z *ZapSign) CancelDocument(ctx context.Context, documentToken, reason string, notifySigners bool) (any, error) {
	return z.Call(ctx, "POST", "/refuse/", nil, Object{
		"doc_token": documentToken, "rejected_reason": reason, "notify_signer": notifySigners,
	})
}

// PlaceSignatures positions signatures and initials (rubricas) on the pages.
func (z *ZapSign) PlaceSignatures(ctx context.Context, documentToken string, rubricas []Object) (any, error) {
	return z.Call(ctx, "POST", "/docs/"+token(documentToken)+"/place-signatures/", nil, Object{"rubricas": rubricas})
}

// Signer returns one signer.
func (z *ZapSign) Signer(ctx context.Context, signerToken string) (any, error) {
	return z.Call(ctx, "GET", "/signers/"+token(signerToken)+"/", nil, nil)
}

// AddSigner adds a signer to a document.
func (z *ZapSign) AddSigner(ctx context.Context, documentToken string, data Object) (any, error) {
	return z.Call(ctx, "POST", "/docs/"+token(documentToken)+"/add-signer/", nil, data)
}

// UpdateSigner changes a signer.
func (z *ZapSign) UpdateSigner(ctx context.Context, signerToken string, data Object) (any, error) {
	return z.Call(ctx, "POST", "/signers/"+token(signerToken)+"/", nil, data)
}

// DeleteSigner removes a signer.
func (z *ZapSign) DeleteSigner(ctx context.Context, signerToken string) (any, error) {
	return z.Call(ctx, "DELETE", "/signer/"+token(signerToken)+"/remove/", nil, nil)
}

// SignInBatch signs several documents at once as the account user.
func (z *ZapSign) SignInBatch(ctx context.Context, userToken string, signerTokens []string) (any, error) {
	return z.Call(ctx, "POST", "/sign/", nil, Object{"user_token": userToken, "signer_tokens": signerTokens})
}

// VerifyWebhook checks the webhook header value against the configured secret, in constant time.
func (z *ZapSign) VerifyWebhook(received string) bool {
	secret := z.config.WebhookSecret
	return secret != "" && subtle.ConstantTimeCompare([]byte(secret), []byte(received)) == 1
}

// WebhookHeader is the header ZapSign sends the secret in.
func (z *ZapSign) WebhookHeader() string {
	return z.config.WebhookHeader
}

// WebhookEvent is a decoded webhook payload. [ProcessWebhookCall] dispatches it as an event, once
// the stored document is up to date.
type WebhookEvent struct {
	Payload Object
}

// ParseWebhook decodes a webhook body; ok is false without an event_type.
func ParseWebhook(body []byte) (event WebhookEvent, ok bool) {
	if err := json.Unmarshal(body, &event.Payload); err != nil {
		return WebhookEvent{}, false
	}
	_, ok = event.Payload["event_type"].(string)
	return event, ok
}

// Type is event_type, e.g. doc_signed, doc_refused or doc_deleted.
func (e WebhookEvent) Type() string {
	kind, _ := e.Payload["event_type"].(string)
	return kind
}

// DocumentToken is the document's token.
func (e WebhookEvent) DocumentToken() string {
	t, _ := e.Payload["token"].(string)
	return t
}

// Status is the normalized document status; ok is false when the payload has none.
func (e WebhookEvent) Status() (status Status, ok bool) {
	raw, ok := e.Payload["status"].(string)
	if !ok {
		return "", false
	}
	return NormalizeStatus(raw), true
}
