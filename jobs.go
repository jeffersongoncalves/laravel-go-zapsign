package zapsign

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/httpclient"
	"go.laravel.com/model"
	"go.laravel.com/queue"
	"go.laravel.com/rate"
	"go.laravel.com/storage"
	"go.laravel.com/web"
)

const (
	// maxWebhookBody caps what the webhook route reads.
	maxWebhookBody = 10 << 20
	// maxFile caps what CreateDocument reads into memory from a storage disk.
	maxFile = 64 << 20
)

// Dispatch queues one of the package's jobs on the configured connection and queue.
func (z *ZapSign) Dispatch(ctx context.Context, job any) (queue.JobID, error) {
	pending := queue.Delay(0)
	if z.config.QueueConnection != "" {
		pending = pending.OnConnection(z.config.QueueConnection)
	}
	if z.config.Queue != "" {
		pending = pending.OnQueue(z.config.Queue)
	}
	return pending.Dispatch(ctx, job)
}

// throttle keeps the jobs of every worker under RateLimit requests per minute: a job over the
// limit goes back to the queue until there is room. So does one the API answers with a 429.
func throttle(ctx context.Context, next func(ctx context.Context) error) error {
	cfg := From(ctx).config
	if cfg.RateLimit > 0 {
		hash := sha256.Sum256([]byte(cfg.Token))
		if _, err := rate.Attempt(ctx, "zapsign:"+hex.EncodeToString(hash[:]), rate.PerMinute(cfg.RateLimit)); err != nil {
			return err
		}
	}
	err := next(ctx)
	var limited *RateLimitError
	if errors.As(err, &limited) {
		return queue.Release(time.Duration(limited.RetryAfter) * time.Second)
	}
	return err
}

// CreateDocument creates a document at ZapSign (from a file, a URL or a template) and stores it
// with its signers.
type CreateDocument struct {
	Data Object // body of ZapSign.CreateDocument or ZapSign.CreateDocumentFromTemplate
	// Path is a .pdf or .docx sent as base64: a path on the storage disk Disk, or a local path when
	// Disk is "". Leave it "" when Data has url_pdf, url_docx or template_id.
	Path         string
	Disk         string
	FromTemplate bool
	// DocumentableType and DocumentableID link the document to one of the app's models.
	DocumentableType string
	DocumentableID   string
}

func (CreateDocument) JobName() string { return "zapsign.create-document" }

func (CreateDocument) JobOptions() queue.Options { return queue.Options{RetryFor: 24 * time.Hour} }

func (CreateDocument) Middleware() []queue.Middleware { return []queue.Middleware{throttle} }

// Handle never retries after an error other than a rate limit: the document may already exist at
// ZapSign, and the credits be spent.
func (j CreateDocument) Handle(ctx context.Context) error {
	data := maps.Clone(j.Data)
	if data == nil {
		data = Object{}
	}
	if j.Path != "" {
		contents, err := j.read(ctx)
		if err != nil {
			return queue.Fail(err)
		}
		field := "base64_pdf"
		if strings.EqualFold(path.Ext(j.Path), ".docx") {
			field = "base64_docx"
		}
		data[field] = base64.StdEncoding.EncodeToString(contents)
	}
	create := From(ctx).CreateDocument
	if j.FromTemplate {
		create = From(ctx).CreateDocumentFromTemplate
	}
	created, err := create(ctx, data, false)
	var limited *RateLimitError
	if errors.As(err, &limited) {
		return err
	}
	if err != nil {
		return queue.Fail(err)
	}
	document, _ := created.(Object)
	if _, err := StoreDocument(ctx, document, j.DocumentableType, j.DocumentableID); err != nil {
		return queue.Fail(err)
	}
	return nil
}

func (j CreateDocument) read(ctx context.Context) ([]byte, error) {
	if j.Disk == "" {
		return os.ReadFile(j.Path)
	}
	return storage.Use(j.Disk).GetWithLimit(ctx, j.Path, maxFile)
}

// SyncDocument fetches a document from the API and stores it with its signers. Dispatches for the
// same document within a few seconds collapse into one.
type SyncDocument struct {
	Token string
}

func (SyncDocument) JobName() string { return "zapsign.sync-document" }

func (SyncDocument) JobOptions() queue.Options {
	return queue.Options{RetryFor: 24 * time.Hour, MaxErrors: 3, Backoff: []time.Duration{10 * time.Second, time.Minute},
		DebounceFor: 5 * time.Second, MaxWait: time.Minute}
}

func (j SyncDocument) DebounceID() string { return j.Token }

func (SyncDocument) Middleware() []queue.Middleware { return []queue.Middleware{throttle} }

func (j SyncDocument) Handle(ctx context.Context) error {
	_, err := sync(ctx, j.Token)
	return err
}

func sync(ctx context.Context, documentToken string) (Document, error) {
	found, err := From(ctx).Document(ctx, documentToken)
	if err != nil {
		return Document{}, err
	}
	data, _ := found.(Object)
	return StoreDocument(ctx, data, "", "")
}

// StoreSignedFile downloads the signed PDF to Config.FilesDisk and saves its path in
// Document.SignedFilePath.
type StoreSignedFile struct {
	Document Document `queue:"model"`
}

func (StoreSignedFile) JobName() string { return "zapsign.store-signed-file" }

func (StoreSignedFile) JobOptions() queue.Options {
	return queue.Options{RetryFor: 24 * time.Hour, MaxErrors: 3, Backoff: []time.Duration{10 * time.Second, time.Minute},
		Timeout: 3 * time.Minute}
}

func (StoreSignedFile) Middleware() []queue.Middleware { return []queue.Middleware{throttle} }

func (j StoreSignedFile) Handle(ctx context.Context) error {
	cfg := From(ctx).config
	if cfg.FilesDisk == "" {
		return queue.Fail(errors.New("zapsign: no files disk is configured (ZAPSIGN_FILES_DISK)"))
	}
	// Always ask for a fresh link: the stored one may have expired.
	document, err := sync(ctx, j.Document.Token)
	if err != nil || document.SignedFile == nil {
		return err
	}
	res, err := httpclient.Timeout(2*time.Minute).Get(ctx, *document.SignedFile)
	if err != nil {
		return err
	}
	if res.Failed() {
		return fmt.Errorf("zapsign: downloading the signed file failed with status %d", res.Status)
	}
	file := path.Join(strings.Trim(cfg.FilesDirectory, "/"), document.Token+".pdf")
	if err := storage.Use(cfg.FilesDisk).Put(ctx, file, res.Body); err != nil {
		return err
	}
	return model.Update(ctx, &document, db.Values{"signed_file_path": file})
}

// ProcessWebhookCall applies a stored webhook to the stored document and signers, then dispatches
// its [WebhookEvent].
type ProcessWebhookCall struct {
	Call WebhookCall `queue:"model"`
}

func (ProcessWebhookCall) JobName() string { return "zapsign.process-webhook-call" }

func (ProcessWebhookCall) JobOptions() queue.Options {
	return queue.Options{Tries: 3, Backoff: []time.Duration{10 * time.Second, time.Minute}}
}

func (j ProcessWebhookCall) Handle(ctx context.Context) error {
	received := WebhookEvent{Payload: j.Call.Payload.V}
	err := db.Transaction(ctx, func(ctx context.Context) error { return apply(ctx, received) })
	if err != nil {
		return errors.Join(err, model.Update(ctx, &j.Call, db.Values{"exception": err.Error()}))
	}
	if err := model.Update(ctx, &j.Call, db.Values{"processed_at": date.Now(ctx), "exception": nil}); err != nil {
		return err
	}
	return event.Dispatch(ctx, received)
}

// apply relies on every ZapSign event carrying the whole document at the root of the body.
func apply(ctx context.Context, received WebhookEvent) error {
	id := received.DocumentToken()
	if id == "" {
		return nil
	}
	if received.Type() == "doc_deleted" {
		document, err := Documents().WhereEq("token", id).First(ctx)
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		return model.Update(ctx, &document, db.Values{"deleted_at": date.Now(ctx)})
	}
	document, err := StoreDocument(ctx, received.Payload, "", "")
	if err != nil {
		return err
	}
	if z := From(ctx); document.IsSigned() && document.SignedFilePath == nil && z.config.FilesDisk != "" {
		_, err = z.Dispatch(ctx, StoreSignedFile{Document: document})
	}
	return err
}

// receive is the webhook route: it checks the secret, stores the call once per body and leaves the
// work to the queue, because ZapSign expects a fast 200.
func (z *ZapSign) receive(r *web.Request) *web.Response {
	if !z.VerifyWebhook(r.Header.Get(z.config.WebhookHeader)) {
		return web.Abort(http.StatusForbidden)
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxWebhookBody))
	if err != nil {
		return web.Abort(http.StatusBadRequest)
	}
	received, ok := ParseWebhook(body)
	if !ok {
		return web.Abort(http.StatusBadRequest)
	}
	values := db.Values{"event_type": received.Type(), "payload": db.NewJSON(received.Payload)}
	setText(values, "document_token", received.DocumentToken())
	hash := sha1.Sum(body)
	call, created, err := model.FirstOrCreate[WebhookCall](r, db.Values{"hash": hex.EncodeToString(hash[:])}, values)
	if err != nil {
		return web.Fail(err)
	}
	if created {
		if _, err := z.Dispatch(r, ProcessWebhookCall{Call: call}); err != nil {
			// Forget the call, or the redelivery would be taken for a duplicate and lost.
			return web.Fail(errors.Join(err, model.Delete(r, &call)))
		}
	}
	return web.Text("")
}

// PruneWebhookCalls deletes the calls received more than WebhookPruneAfterDays ago. Register
// schedules it daily when the webhook route is on.
func PruneWebhookCalls(ctx context.Context) (int64, error) {
	before := date.Now(ctx).AddDate(0, 0, -From(ctx).config.WebhookPruneAfterDays)
	return model.Query[WebhookCall]().Where("created_at", "<", before).Delete(ctx)
}
