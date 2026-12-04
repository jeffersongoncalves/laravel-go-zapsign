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
| `ZAPSIGN_WEBHOOK_SECRET` | none |
| `ZAPSIGN_WEBHOOK_HEADER` | `X-ZapSign-Secret` |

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

## Webhooks

ZapSign sends the shared secret in a header. It isn't an HMAC:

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
