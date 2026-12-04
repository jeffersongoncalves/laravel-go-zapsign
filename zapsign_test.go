package zapsign_test

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"

	zapsign "github.com/jeffersongoncalves/laravel-go-zapsign"
)

func newApp(t *testing.T) *laraveltest.Client {
	t.Helper()
	return laraveltest.New(t, laravel.Options{Packages: []laravel.Package{zapsign.New()}},
		laraveltest.Env(map[string]string{"ZAPSIGN_TOKEN": "tok", "ZAPSIGN_WEBHOOK_SECRET": "shh"}))
}

func TestEndpointsAndBodies(t *testing.T) {
	client := newApp(t)
	fake := httpclienttest.New(client).Respond("*", httpclienttest.JSON(map[string]any{"token": "doc1"}))
	z := zapsign.From(client.Context())
	ctx := client.Context()

	for _, call := range []func() (any, error){
		func() (any, error) { return z.CreateDocument(ctx, zapsign.Object{"name": "Contract"}, true) },
		func() (any, error) { return z.Documents(ctx, 2, url.Values{"folder_path": {"/x"}}) },
		func() (any, error) { return z.CancelDocument(ctx, "doc1", "typo", true) },
		func() (any, error) { return z.DeleteSigner(ctx, "s1") },
	} {
		if _, err := call(); err != nil {
			t.Fatal(err)
		}
	}

	fake.AssertSent(func(req *httpclienttest.Request) bool {
		return req.Method == "POST" && req.URL == "https://api.zapsign.com.br/api/v1/docs/async/" &&
			req.HasHeader("Authorization", "Bearer tok")
	})
	fake.AssertSent(func(req *httpclienttest.Request) bool {
		return strings.Contains(req.URL, "page=2") && strings.Contains(req.URL, "folder_path=")
	})
	fake.AssertSent(func(req *httpclienttest.Request) bool {
		body := req.Data()
		return strings.HasSuffix(req.URL, "/refuse/") && body["doc_token"] == "doc1" &&
			body["rejected_reason"] == "typo" && body["notify_signer"] == true
	})
	fake.AssertSent(func(req *httpclienttest.Request) bool {
		return req.Method == "DELETE" && strings.HasSuffix(req.URL, "/signer/s1/remove/")
	})
}

func TestErrors(t *testing.T) {
	client := newApp(t)
	httpclienttest.New(client).
		Respond("*/docs/bad/", httpclienttest.JSON(map[string]any{"detail": "Not found"}).WithStatus(400)).
		Respond("*/docs/busy/", httpclienttest.Text("").WithStatus(429).WithHeader("Retry-After", "5"))
	z := zapsign.From(client.Context())
	ctx := client.Context()

	var apiErr *zapsign.APIError
	if _, err := z.Document(ctx, "bad"); !errors.As(err, &apiErr) || apiErr.Status != 400 || apiErr.Message != "Not found" {
		t.Errorf("err = %v", err)
	}
	var limit *zapsign.RateLimitError
	if _, err := z.Document(ctx, "busy"); !errors.As(err, &limit) || limit.RetryAfter != 5 {
		t.Errorf("err = %v", err)
	}
	if _, err := zapsign.WithConfig(zapsign.DefaultConfig()).Document(ctx, "x"); !errors.Is(err, zapsign.ErrMissingToken) {
		t.Errorf("err = %v", err)
	}
}

func TestWebhookSecretAndEvent(t *testing.T) {
	client := newApp(t)
	z := zapsign.From(client.Context())
	if !z.VerifyWebhook("shh") || z.VerifyWebhook("nope") || zapsign.WithConfig(zapsign.DefaultConfig()).VerifyWebhook("") {
		t.Error("secret checks")
	}
	if z.WebhookHeader() != "X-ZapSign-Secret" {
		t.Errorf("header = %s", z.WebhookHeader())
	}

	event, ok := zapsign.ParseWebhook([]byte(`{"event_type":"doc_signed","token":"doc1","status":"assinado"}`))
	status, hasStatus := event.Status()
	if !ok || event.Type() != "doc_signed" || event.DocumentToken() != "doc1" || !hasStatus || status != zapsign.Signed {
		t.Errorf("event = %+v", event)
	}
	if _, ok := zapsign.ParseWebhook([]byte(`{}`)); ok {
		t.Error("no event_type")
	}
	if zapsign.NormalizeStatus("recusado") != zapsign.Refused {
		t.Error("recusado")
	}
}
