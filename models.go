package zapsign

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/schema"
)

// Document is a ZapSign document kept in the database. Write it with [StoreDocument]. Deleted
// documents keep their row, with DeletedAt set: read through [Documents] to leave them out.
type Document struct {
	ID    int64  `json:"id"`
	Token string `json:"token"`
	// DocumentableType and DocumentableID point at the app's model the document belongs to.
	DocumentableType *string `json:"documentable_type"`
	DocumentableID   *string `json:"documentable_id" db:"documentable_id"`
	ExternalID       *string `json:"external_id" db:"external_id"`
	Name             *string `json:"name"`
	Status           Status  `json:"status" db:",default"`
	Sandbox          bool    `json:"sandbox"`
	// OriginalFile and SignedFile are ZapSign links, which expire after 60 minutes.
	OriginalFile *string `json:"original_file"`
	SignedFile   *string `json:"signed_file"`
	// SignedFilePath is the copy [StoreSignedFile] made on Config.FilesDisk.
	SignedFilePath *string          `json:"signed_file_path"`
	RejectedReason *string          `json:"rejected_reason"`
	FinishedAt     *time.Time       `json:"finished_at"`
	Payload        *db.JSON[Object] `json:"payload"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
	DeletedAt      *time.Time       `json:"deleted_at"`
}

func (Document) TableName() string { return "zapsign_documents" }

// IsSigned reports whether every signer signed.
func (d Document) IsSigned() bool { return d.Status == Signed }

// IsRefused reports whether the document was refused or cancelled.
func (d Document) IsRefused() bool { return d.Status == Refused }

// Signers are the document's stored signers.
func (d Document) Signers(ctx context.Context) ([]Signer, error) {
	return model.Query[Signer]().WhereEq("document_id", d.ID).OrderBy("id").Get(ctx)
}

// Documents queries the documents that weren't deleted.
func Documents() *model.Builder[Document] {
	return model.Query[Document]().WhereNull("deleted_at")
}

// DocumentsFor queries the documents linked to one of the app's models, e.g.
// DocumentsFor(model.MorphName[models.User](), "42").
func DocumentsFor(documentableType, documentableID string) *model.Builder[Document] {
	return Documents().WhereEq("documentable_type", documentableType).WhereEq("documentable_id", documentableID)
}

// Signer is one signer of a stored document.
type Signer struct {
	ID          int64            `json:"id"`
	DocumentID  int64            `json:"document_id"`
	Token       string           `json:"token"`
	ExternalID  *string          `json:"external_id" db:"external_id"`
	Name        *string          `json:"name"`
	Email       *string          `json:"email"`
	Phone       *string          `json:"phone"`
	Status      *string          `json:"status"` // as ZapSign sends it, e.g. new, link-opened, signed
	SignURL     *string          `json:"sign_url" db:"sign_url"`
	TimesViewed int              `json:"times_viewed"`
	LastViewAt  *time.Time       `json:"last_view_at"`
	SignedAt    *time.Time       `json:"signed_at"`
	Payload     *db.JSON[Object] `json:"payload"`
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
}

func (Signer) TableName() string { return "zapsign_signers" }

// HasSigned reports whether the signer signed.
func (s Signer) HasSigned() bool { return s.SignedAt != nil }

// WebhookCall is one received webhook. Hash is the sha1 of the body: ZapSign sends no event id, so
// it is what keeps a redelivery from being processed twice.
type WebhookCall struct {
	ID            int64           `json:"id"`
	Hash          string          `json:"hash"`
	EventType     string          `json:"event_type"`
	DocumentToken *string         `json:"document_token"`
	Payload       db.JSON[Object] `json:"payload"`
	ProcessedAt   *time.Time      `json:"processed_at"`
	Exception     *string         `json:"exception"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

func (WebhookCall) TableName() string { return "zapsign_webhook_calls" }

// Migrations creates the zapsign_* tables; Register adds them.
var Migrations = []db.Migration{{Name: "2026_12_11_100000_create_zapsign_tables", Run: func(ctx context.Context) error {
	if err := schema.Create(ctx, "zapsign_documents", func(t *schema.Blueprint) {
		t.ID()
		t.String("token").Unique()
		// String keys, so the linked model can use int, UUID or ULID ids.
		t.String("documentable_type").Nullable()
		t.String("documentable_id").Nullable()
		t.String("external_id").Nullable().Index()
		t.String("name").Nullable()
		t.String("status").Length(20).Default("pending").Index()
		t.Boolean("sandbox").Default(false)
		t.Text("original_file").Nullable()
		t.Text("signed_file").Nullable()
		t.String("signed_file_path").Nullable()
		t.Text("rejected_reason").Nullable()
		t.Timestamp("finished_at").Nullable()
		t.JSON("payload").Nullable()
		t.Timestamps()
		t.SoftDeletes()
		t.Index("documentable_type", "documentable_id")
	}); err != nil {
		return err
	}
	if err := schema.Create(ctx, "zapsign_signers", func(t *schema.Blueprint) {
		t.ID()
		t.ForeignID("document_id").References("zapsign_documents").CascadeOnDelete()
		t.String("token").Unique()
		t.String("external_id").Nullable()
		t.String("name").Nullable()
		t.String("email").Nullable()
		t.String("phone").Nullable()
		t.String("status").Length(30).Nullable()
		t.Text("sign_url").Nullable()
		t.Integer("times_viewed").Default(0)
		t.Timestamp("last_view_at").Nullable()
		t.Timestamp("signed_at").Nullable()
		t.JSON("payload").Nullable()
		t.Timestamps()
	}); err != nil {
		return err
	}
	return schema.Create(ctx, "zapsign_webhook_calls", func(t *schema.Blueprint) {
		t.ID()
		t.String("hash").Length(40).Unique()
		t.String("event_type").Index()
		t.String("document_token").Nullable().Index()
		t.JSON("payload")
		t.Timestamp("processed_at").Nullable()
		t.Text("exception").Nullable()
		t.Timestamps()
	})
}}}

// StoreDocument upserts a document, as returned by the API or sent by a webhook, with its signers.
// Fields the payload doesn't carry keep their stored value; when it lists signers, the stored ones
// missing from the list are removed. documentableType and documentableID link the document to one
// of the app's models; leave them "" to keep the current link.
func StoreDocument(ctx context.Context, data Object, documentableType, documentableID string) (Document, error) {
	id := text(data["token"])
	if id == "" {
		return Document{}, errors.New("zapsign: the document has no token")
	}
	values := db.Values{"payload": db.NewJSON(data)}
	for _, field := range []string{"name", "external_id", "original_file", "signed_file", "rejected_reason"} {
		setText(values, field, data[field])
	}
	if status := text(data["status"]); status != "" {
		values["status"] = NormalizeStatus(status)
	}
	if sandbox, ok := data["sandbox"]; ok {
		values["sandbox"] = sandbox == true
	}
	if documentableType != "" {
		values["documentable_type"], values["documentable_id"] = documentableType, documentableID
	}

	var document Document
	err := db.Transaction(ctx, func(ctx context.Context) error {
		var err error
		document, _, err = model.UpdateOrCreate[Document](ctx, db.Values{"token": id}, values)
		if err != nil {
			return err
		}
		if document.Status != Pending && document.FinishedAt == nil {
			if err := model.Update(ctx, &document, db.Values{"finished_at": date.Now(ctx)}); err != nil {
				return err
			}
		}
		signers, ok := data["signers"].([]any)
		if !ok {
			return nil
		}
		tokens := make([]string, 0, len(signers))
		for _, item := range signers {
			signer, _ := item.(Object)
			if err := storeSigner(ctx, document, signer); err != nil {
				return err
			}
			tokens = append(tokens, text(signer["token"]))
		}
		_, err = model.Query[Signer]().WhereEq("document_id", document.ID).WhereNotIn("token", tokens).Delete(ctx)
		return err
	})
	return document, err
}

func storeSigner(ctx context.Context, document Document, data Object) error {
	id := text(data["token"])
	if id == "" {
		return errors.New("zapsign: the signer has no token")
	}
	values := db.Values{"document_id": document.ID, "payload": db.NewJSON(data)}
	for _, field := range []string{"external_id", "name", "email", "status"} {
		setText(values, field, data[field])
	}
	setText(values, "phone", text(data["phone_country"])+text(data["phone_number"]))
	setText(values, "sign_url", data["signing_url"])
	setText(values, "sign_url", data["sign_url"])
	if views, ok := data["times_viewed"].(float64); ok {
		values["times_viewed"] = int(views)
	}
	for _, field := range []string{"last_view_at", "signed_at"} {
		at, err := timestamp(text(data[field]))
		if err != nil {
			return err
		}
		if at != nil {
			values[field] = at
		}
	}
	_, _, err := model.UpdateOrCreate[Signer](ctx, db.Values{"token": id}, values)
	return err
}

// text reads a JSON string or number; anything else is "".
func text(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

// setText sets column only when the payload carries the value.
func setText(values db.Values, column string, value any) {
	if v := text(value); v != "" {
		values[column] = v
	}
}

func timestamp(value string) (*time.Time, error) {
	if value == "" {
		return nil, nil
	}
	for _, layout := range []string{time.RFC3339, time.DateTime, "2006-01-02T15:04:05"} {
		if at, err := time.Parse(layout, value); err == nil {
			at = at.UTC()
			return &at, nil
		}
	}
	return nil, fmt.Errorf("zapsign: unknown date %q", value)
}
