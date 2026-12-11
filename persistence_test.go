package zapsign_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/eventtest"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/queuetest"
	"go.laravel.com/storage"
	"go.laravel.com/webtest"

	zapsign "github.com/jeffersongoncalves/laravel-go-zapsign"
)

type object = zapsign.Object

func newDBApp(t *testing.T, env map[string]string) *laraveltest.Client {
	t.Helper()
	vars := map[string]string{"DATABASE_URL": "sqlite::memory:", "ZAPSIGN_TOKEN": "tok", "ZAPSIGN_WEBHOOK_SECRET": "webhook-secret"}
	maps.Copy(vars, env)
	return laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{zapsign.New()},
	}, laraveltest.Env(vars), laraveltest.RefreshDatabase, laraveltest.FakeDisk("local"))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func first(t *testing.T, client *laraveltest.Client) zapsign.Document {
	t.Helper()
	document, err := zapsign.Documents().First(client.Context())
	must(t, err)
	return document
}

func signers(t *testing.T, client *laraveltest.Client) []zapsign.Signer {
	t.Helper()
	list, err := first(t, client).Signers(client.Context())
	must(t, err)
	return list
}

func count[T any](t *testing.T, client *laraveltest.Client) int {
	t.Helper()
	n, err := model.Query[T]().Count(client.Context())
	must(t, err)
	return n
}

func apiDocument(status string, secondSigned any) object {
	signed := any(nil)
	if status == "signed" {
		signed = "https://files/signed.pdf"
	}
	return object{
		"token": "doc-1", "external_id": "order-9", "name": "Contract", "status": status, "sandbox": true,
		"original_file": "https://files/original.pdf", "signed_file": signed,
		"signers": []any{
			object{"token": "sig-1", "name": "Ana", "email": "ana@example.com", "phone_country": "55", "phone_number": "11999990000", "status": "signed",
				"sign_url": "https://app.zapsign.co/verificar/sig-1", "times_viewed": float64(2), "last_view_at": "2025-01-30T10:00:00.123456Z", "signed_at": "2025-01-30T10:05:00Z"},
			object{"token": "sig-2", "name": "Bia", "email": "", "status": "new", "times_viewed": float64(0), "last_view_at": nil, "signed_at": secondSigned},
		},
	}
}

func deliver(t *testing.T, client *laraveltest.Client, kind string, document object, secret string) *webtest.Response {
	t.Helper()
	payload := maps.Clone(document)
	if kind != "" {
		payload["event_type"] = kind
	}
	body, err := json.Marshal(payload)
	must(t, err)
	req := httptest.NewRequest("POST", "/zapsign/webhook", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ZapSign-Secret", secret)
	return client.Do(req)
}

func TestCreatesTheDocumentFromADiskAndLinksItToAModel(t *testing.T) {
	client := newDBApp(t, nil)
	ctx := client.Context()
	must(t, storage.Use("local").Put(ctx, "contracts/contract.pdf", []byte("%PDF-1.4")))
	fake := httpclienttest.New(client).Respond("*", httpclienttest.JSON(apiDocument("pending", nil)))

	_, err := zapsign.From(ctx).Dispatch(ctx, zapsign.CreateDocument{
		Data: object{"name": "Contract", "signers": []object{{"name": "Ana"}}},
		Path: "contracts/contract.pdf", Disk: "local", DocumentableType: "user", DocumentableID: "7",
	})
	must(t, err)

	document, err := zapsign.DocumentsFor("user", "7").First(ctx)
	must(t, err)
	if document.Token != "doc-1" || *document.ExternalID != "order-9" || !document.Sandbox || document.Status != zapsign.Pending || document.FinishedAt != nil {
		t.Errorf("document = %+v", document)
	}
	ana := signers(t, client)[0]
	if *ana.Phone != "5511999990000" || *ana.SignURL != "https://app.zapsign.co/verificar/sig-1" || ana.TimesViewed != 2 || ana.LastViewAt == nil || !ana.HasSigned() {
		t.Errorf("signer = %+v", ana)
	}
	fake.AssertSent(func(req *httpclienttest.Request) bool {
		body, _ := req.JSON[map[string]any]()
		return body["base64_pdf"] == base64.StdEncoding.EncodeToString([]byte("%PDF-1.4")) && body["name"] == "Contract"
	})
}

func TestCreatesDocumentsFromTemplates(t *testing.T) {
	client := newDBApp(t, nil)
	fake := httpclienttest.New(client).Respond("*", httpclienttest.JSON(apiDocument("pending", nil)))

	client.Attempt(zapsign.CreateDocument{Data: object{"template_id": "t-1"}, FromTemplate: true}).AssertSucceeded()

	fake.AssertSent(func(req *httpclienttest.Request) bool { return strings.HasSuffix(req.URL, "/models/create-doc/") })
	first(t, client)
}

func TestCreateDocumentIsNeverRetriedAfterAnError(t *testing.T) {
	client := newDBApp(t, nil)
	httpclienttest.New(client).Respond("*", httpclienttest.Text("oops").WithStatus(502))

	result := client.Attempt(zapsign.CreateDocument{Data: object{"url_pdf": "https://acme.test/a.pdf"}}).AssertFailed()
	var apiErr *zapsign.APIError
	if !errors.As(result.Err, &apiErr) || apiErr.Status != 502 {
		t.Errorf("err = %v", result.Err)
	}
}

func TestJobsGoBackToTheQueueAtTheRateLimit(t *testing.T) {
	client := newDBApp(t, map[string]string{"ZAPSIGN_RATE_LIMIT_MAX_ATTEMPTS": "1"})
	fake := httpclienttest.New(client).Respond("*", httpclienttest.JSON(apiDocument("pending", nil)))

	client.Attempt(zapsign.SyncDocument{Token: "doc-1"}).AssertSucceeded()
	client.Attempt(zapsign.SyncDocument{Token: "doc-1"}).AssertReleased()
	fake.AssertSentCount(1)
}

func TestJobsWaitForTheRetryAfterOfA429(t *testing.T) {
	client := newDBApp(t, nil)
	httpclienttest.New(client).Respond("*", httpclienttest.Text("").WithStatus(429).WithHeader("Retry-After", "7"))

	client.Attempt(zapsign.SyncDocument{Token: "doc-1"}).AssertReleasedAfter(7 * time.Second)
	client.Attempt(zapsign.CreateDocument{Data: object{}}).AssertReleasedAfter(7 * time.Second)
}

func TestSyncUpdatesTheStatusAndRemovesSignersDeletedAtZapSign(t *testing.T) {
	client := newDBApp(t, nil)
	ctx := client.Context()
	_, err := zapsign.StoreDocument(ctx, apiDocument("pending", nil), "user", "7")
	must(t, err)
	refused := apiDocument("recusado", nil)
	refused["rejected_reason"] = "Wrong value"
	refused["signers"] = refused["signers"].([]any)[:1]
	httpclienttest.New(client).Respond("*", httpclienttest.JSON(refused))

	client.Attempt(zapsign.SyncDocument{Token: "doc-1"}).AssertSucceeded()

	document := first(t, client)
	if !document.IsRefused() || *document.RejectedReason != "Wrong value" || document.FinishedAt == nil || *document.DocumentableID != "7" {
		t.Errorf("document = %+v", document)
	}
	if list := signers(t, client); len(list) != 1 || list[0].Token != "sig-1" {
		t.Errorf("signers = %+v", list)
	}

	// Without a signers list the stored ones stay; an empty list removes them all.
	_, err = zapsign.StoreDocument(ctx, object{"token": "doc-1"}, "", "")
	must(t, err)
	if len(signers(t, client)) != 1 || *first(t, client).Name != "Contract" {
		t.Error("fields the payload doesn't carry should stay")
	}
	_, err = zapsign.StoreDocument(ctx, object{"token": "doc-1", "signers": []any{}}, "", "")
	must(t, err)
	if len(signers(t, client)) != 0 {
		t.Error("want no signers")
	}
}

func TestStoresTheSignedFileFromAFreshLink(t *testing.T) {
	client := newDBApp(t, map[string]string{"ZAPSIGN_FILES_DISK": "local"})
	ctx := client.Context()
	document, err := zapsign.StoreDocument(ctx, apiDocument("pending", nil), "", "")
	must(t, err)
	httpclienttest.New(client).
		Respond("https://api.zapsign.com.br/*", httpclienttest.JSON(apiDocument("signed", "2025-01-31T10:00:00Z"))).
		Respond("https://files/*", httpclienttest.Text("%PDF-signed"))

	client.Attempt(zapsign.StoreSignedFile{Document: document}).AssertSucceeded()

	if file := first(t, client).SignedFilePath; file == nil || *file != "zapsign/doc-1.pdf" {
		t.Fatalf("path = %v", file)
	}
	contents, err := storage.Use("local").Get(ctx, "zapsign/doc-1.pdf")
	if err != nil || string(contents) != "%PDF-signed" {
		t.Errorf("contents = %s, %v", contents, err)
	}
}

func TestWebhookStoresTheCallSyncsAndDispatchesTheEvent(t *testing.T) {
	client := newDBApp(t, nil)
	events := eventtest.New(client, eventtest.Only(zapsign.WebhookEvent{}))

	deliver(t, client, "doc_created", apiDocument("pending", nil), "webhook-secret").AssertOK()

	if document := first(t, client); *document.Name != "Contract" || document.Status != zapsign.Pending || len(signers(t, client)) != 2 {
		t.Errorf("document = %+v", document)
	}
	call, err := model.Query[zapsign.WebhookCall]().First(client.Context())
	must(t, err)
	if call.EventType != "doc_created" || *call.DocumentToken != "doc-1" || call.ProcessedAt == nil {
		t.Errorf("call = %+v", call)
	}
	events.AssertDispatched(func(e zapsign.WebhookEvent) bool {
		return e.Type() == "doc_created" && e.DocumentToken() == "doc-1"
	})
}

func TestASignedDocumentQueuesTheFileDownload(t *testing.T) {
	client := newDBApp(t, map[string]string{"ZAPSIGN_FILES_DISK": "local", "ZAPSIGN_QUEUE": "signatures"})
	queued := queuetest.New(client, queuetest.Only(zapsign.StoreSignedFile{}))

	deliver(t, client, "doc_signed", apiDocument("signed", "2025-01-31T12:22:30Z"), "webhook-secret").AssertOK()

	document := first(t, client)
	if !document.IsSigned() || *document.SignedFile != "https://files/signed.pdf" || document.FinishedAt == nil || !signers(t, client)[1].HasSigned() {
		t.Errorf("document = %+v", document)
	}
	queued.AssertPushed(func(job queuetest.Job[zapsign.StoreSignedFile]) bool {
		return job.Job.Document.ID == document.ID && job.Queue == "signatures"
	})
}

func TestNoFileDownloadWithoutADisk(t *testing.T) {
	client := newDBApp(t, nil)
	queued := queuetest.New(client, queuetest.Only(zapsign.StoreSignedFile{}))
	deliver(t, client, "doc_signed", apiDocument("signed", nil), "webhook-secret").AssertOK()
	queued.AssertNothingPushed()
}

func TestRefusedAndDeletedDocuments(t *testing.T) {
	client := newDBApp(t, nil)
	deliver(t, client, "doc_refused", apiDocument("recusado", nil), "webhook-secret").AssertOK()
	if !first(t, client).IsRefused() {
		t.Error("want refused")
	}
	deliver(t, client, "doc_deleted", apiDocument("pending", nil), "webhook-secret").AssertOK()
	if live, err := zapsign.Documents().Count(client.Context()); err != nil || live != 0 || count[zapsign.Document](t, client) != 1 {
		t.Errorf("live = %d, %v", live, err)
	}
}

func TestARedeliveredBodyIsProcessedOnce(t *testing.T) {
	client := newDBApp(t, nil)
	queued := queuetest.New(client, queuetest.Only(zapsign.ProcessWebhookCall{}))
	for range 2 {
		deliver(t, client, "doc_signed", apiDocument("pending", nil), "webhook-secret").AssertOK()
	}
	if count[zapsign.WebhookCall](t, client) != 1 {
		t.Error("want one call")
	}
	queued.AssertPushedTimes[zapsign.ProcessWebhookCall](1)
}

func TestRejectsBadSecretsAndPayloads(t *testing.T) {
	client := newDBApp(t, nil)
	for _, secret := range []string{"nope", ""} {
		deliver(t, client, "doc_signed", apiDocument("pending", nil), secret).AssertForbidden()
	}
	deliver(t, client, "", apiDocument("pending", nil), "webhook-secret").AssertStatus(400)
	if count[zapsign.WebhookCall](t, client) != 0 {
		t.Error("nothing should be stored")
	}
}

func TestAFailedCallKeepsItsErrorAndTheRedeliveryIsProcessed(t *testing.T) {
	client := newDBApp(t, nil)
	call := zapsign.WebhookCall{Hash: "h", EventType: "doc_signed", Payload: db.NewJSON(object{
		"event_type": "doc_signed", "token": "doc-1", "signers": []any{object{"name": "no token"}},
	})}
	must(t, model.Create(client.Context(), &call))
	client.Attempt(zapsign.ProcessWebhookCall{Call: call}).AssertFailed()
	must(t, model.Refresh(client.Context(), &call))
	if call.Exception == nil || call.ProcessedAt != nil || count[zapsign.Document](t, client) != 0 {
		t.Errorf("call = %+v", call)
	}

	// The sync queue runs the job in the request, so its error is the dispatch's: the call is forgotten.
	broken := object{"token": "doc-2", "signers": []any{object{"name": "no token"}}}
	deliver(t, client, "doc_signed", broken, "webhook-secret").AssertStatus(500)
	if count[zapsign.WebhookCall](t, client) != 1 {
		t.Error("the refused call should be forgotten")
	}
}

func TestPruneDeletesOldCalls(t *testing.T) {
	client := newDBApp(t, nil)
	ctx := client.Context()
	for hash, age := range map[string]int{"old": 31, "new": 29} {
		call := zapsign.WebhookCall{Hash: hash, EventType: "x", Payload: db.NewJSON(object{}), CreatedAt: client.Now().AddDate(0, 0, -age)}
		must(t, model.Create(ctx, &call))
	}
	deleted, err := zapsign.PruneWebhookCalls(ctx)
	if err != nil || deleted != 1 || count[zapsign.WebhookCall](t, client) != 1 {
		t.Errorf("deleted = %d, %v", deleted, err)
	}
}

func TestNoWebhookRouteWithoutASecret(t *testing.T) {
	client := newDBApp(t, map[string]string{"ZAPSIGN_WEBHOOK_SECRET": ""})
	deliver(t, client, "doc_signed", apiDocument("pending", nil), "webhook-secret").AssertNotFound()
}
