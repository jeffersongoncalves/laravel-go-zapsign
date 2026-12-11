![Laravel Go ZapSign](banners/laravel-go-zapsign.png)

# Laravel Go ZapSign

[![Release](https://img.shields.io/github/v/release/jeffersongoncalves/laravel-go-zapsign?style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-zapsign/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/jeffersongoncalves/laravel-go-zapsign/tests.yml?branch=main&label=tests&style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-zapsign/actions/workflows/tests.yml)
[![License](https://img.shields.io/github/license/jeffersongoncalves/laravel-go-zapsign?style=flat-square)](LICENSE.md)

[ZapSign](https://zapsign.com.br) (Brazilian e-signature) REST client for [Laravel for Go](https://laravel.com/go). It covers:

- documents, created directly or from templates, in sync or async mode
- extra documents and signature placement
- signers
- batch signing and cancellation
- webhook secret verification and event parsing
- documents and signers stored in the database, with queued jobs and a webhook route that keep them up to date

The client is built on the framework's HTTP client, so `httpclienttest` fakes work in your tests.

Go port of [jeffersongoncalves/laravel-zapsign](https://github.com/jeffersongoncalves/laravel-zapsign).

> Laravel for Go is in beta (0.x). This package follows it and may break with it until 1.0.

## Installation

```bash
go get github.com/jeffersongoncalves/laravel-go-zapsign
```

```go
import zapsign "github.com/jeffersongoncalves/laravel-go-zapsign"

laravel.Options{
	Packages: []laravel.Package{zapsign.New()},
}
```

## Configuration

| Env | Default |
|---|---|
| `ZAPSIGN_TOKEN` | none (bearer token) |
| `ZAPSIGN_URL` | `https://api.zapsign.com.br` (sandbox: `https://sandbox.api.zapsign.com.br`) |
| `ZAPSIGN_WEBHOOK_SECRET` | none (also turns the webhook route on) |
| `ZAPSIGN_WEBHOOK_HEADER` | `X-ZapSign-Secret` |
| `ZAPSIGN_WEBHOOK_PATH` | `zapsign/webhook` (empty: no route) |
| `ZAPSIGN_WEBHOOK_PRUNE_AFTER_DAYS` | `30` |
| `ZAPSIGN_RATE_LIMIT_MAX_ATTEMPTS` | `500` per minute, for the jobs (`0`: off) |
| `ZAPSIGN_FILES_DISK`, `ZAPSIGN_FILES_DIRECTORY` | none (no copy of signed PDFs), `zapsign` |
| `ZAPSIGN_QUEUE_CONNECTION`, `ZAPSIGN_QUEUE` | the app's defaults |

## Usage

```go
func send(r *web.Request) *web.Response {
	z := zapsign.From(r)

	doc, err := z.CreateDocument(r, zapsign.Object{
		"name":    "Contract",
		"url_pdf": "https://acme.com/contract.pdf",
		"signers": []zapsign.Object{{"name": "Ada", "email": "ada@acme.com"}},
	}, false)

	z.CreateDocumentFromTemplate(r, zapsign.Object{"template_id": "tpl", "data": []zapsign.Object{}}, true)
	z.Documents(r, 1, url.Values{"folder_path": {"/contracts"}})
	z.AddSigner(r, docToken, zapsign.Object{"name": "Bob", "email": "bob@acme.com"})
	z.PlaceSignatures(r, docToken, []zapsign.Object{{"page": 0, "relative_position_bottom": 10}})
	z.CancelDocument(r, docToken, "Wrong version", true)
	z.SignInBatch(r, userToken, []string{signerToken})
	// ...
}
```

To reach any other endpoint, use `z.Call(ctx, method, path, query, body)`. Paths are relative to `/api/v1`. To build a client without the package's env reading, use `zapsign.WithConfig(cfg)`.

## Verifying webhooks yourself

The webhook route below does this for you. ZapSign sends the shared secret in a header; it isn't an HMAC. To handle webhooks in your own route:

```go
func webhook(r *web.Request) *web.Response {
	z := zapsign.From(r)
	if !z.VerifyWebhook(r.Header.Get(z.WebhookHeader())) {
		return web.Abort(http.StatusUnauthorized)
	}
	body, _ := io.ReadAll(r.Body)
	event, ok := zapsign.ParseWebhook(body)
	if status, _ := event.Status(); ok && status == zapsign.Signed {
		// event.DocumentToken() ...
	}
	return web.NoContent()
}
```

`Status()` normalizes ZapSign's English and Portuguese values (`signed`/`assinado`, `refused`/`recusado`/`rejected`) to `Signed`, `Refused` or `Pending`.

## Database, jobs and webhooks

`Register` also adds the `zapsign_documents`, `zapsign_signers` and `zapsign_webhook_calls` tables (run `migrate`) and four queued jobs:

| Job | Does |
|---|---|
| `CreateDocument` | Creates a document from `Data` (with `url_pdf`, or a `Path` sent as base64 from a storage `Disk` or a local path) or from a template (`FromTemplate`), and stores it with its signers. `DocumentableType`/`DocumentableID` link it to one of your models. |
| `SyncDocument` | Fetches a document and stores it. Dispatches for the same document within 5 seconds collapse into one. |
| `StoreSignedFile` | Copies the signed PDF to `ZAPSIGN_FILES_DISK`, since ZapSign links expire after 60 minutes, and saves its path in `SignedFilePath`. |
| `ProcessWebhookCall` | Applies a stored webhook, then dispatches its `zapsign.WebhookEvent`. |

```go
z := zapsign.From(r)
z.Dispatch(r, zapsign.CreateDocument{
	Data:             zapsign.Object{"name": "Contract", "signers": []zapsign.Object{{"name": "Ada"}}},
	Path:             "contracts/42.pdf",
	Disk:             "local",
	DocumentableType: model.MorphName[models.Order](),
	DocumentableID:   "42",
})

docs, err := zapsign.DocumentsFor(model.MorphName[models.Order](), "42").Get(r)
docs[0].Status // pending, signed or refused
```

`Dispatch` uses `ZAPSIGN_QUEUE_CONNECTION` and `ZAPSIGN_QUEUE`. `zapsign.StoreDocument(ctx, data, type, id)` stores any API or webhook payload:

- Fields the payload doesn't carry keep their stored value.
- When the payload lists signers, stored signers missing from the list are removed.

The jobs stay under `ZAPSIGN_RATE_LIMIT_MAX_ATTEMPTS` requests per minute, counted in the default cache store. Use `database` or `redis` there so every worker shares the count. A job over the limit, or one the API answers with a 429, goes back to the queue. `CreateDocument` is never retried after another error, because the document may already exist and its credits be spent.

With `ZAPSIGN_WEBHOOK_SECRET` set, `POST /zapsign/webhook` (named `zapsign.webhook`, no middleware group) receives the webhooks. Register it at ZapSign with the custom header `X-ZapSign-Secret: <secret>`. The route then:

1. Answers 403 when the header is missing or wrong.
2. Stores the call once per body (ZapSign sends no event id), so redeliveries are ignored.
3. Queues `ProcessWebhookCall`, which updates the document and its signers. With a files disk it also queues `StoreSignedFile` once a document is signed.

Listen for the event to react:

```go
laravel.Listen(func(ctx context.Context, e zapsign.WebhookEvent) error {
	if e.Type() == "doc_signed" {
		// ...
	}
	return nil
})
```

A daily task deletes the calls older than `ZAPSIGN_WEBHOOK_PRUNE_AFTER_DAYS`. A deleted document keeps its row with `DeletedAt` set; `zapsign.Documents()` leaves it out.

## Errors

Where the PHP package throws, this package returns an error:

- **Non-2xx answer:** `*zapsign.APIError{Status, Message, Body}`. `Message` is `detail`, else `message`, else `error`.
- **HTTP 429:** `*zapsign.RateLimitError{RetryAfter}`, in seconds. The API allows 500 requests per minute.
- **No token:** `zapsign.ErrMissingToken`.

## Testing

```bash
go test ./...
```

## License

The MIT License (MIT). See [LICENSE](LICENSE.md).
