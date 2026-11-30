//go:build integration

package app_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/app"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/messaging/domain"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clamav"
	vascrypto "github.com/Fredrick-Kairu/vaspro-v4/internal/platform/crypto"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/objectstore"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/uploads"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/clamd"
)

// withUploads stores recipient files in a real SeaweedFS, scanned by the
// clamd fake, on the harness's clock.
func withUploads(t *testing.T, store **objectstore.Store) func(*app.Deps) {
	t.Helper()
	ctx := context.Background()
	cfg := testkit.StartObjectStorage(t)
	cfg.Bucket = "messaging"
	cfg.PublicEndpoint = cfg.Endpoint
	s, err := objectstore.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	*store = s
	fake, err := clamd.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	kms, err := vascrypto.NewLocalKMS(map[string][]byte{"messaging-files": bytes.Repeat([]byte{5}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	return func(d *app.Deps) {
		upCfg := uploads.DefaultConfig()
		upCfg.KMSKeyID, upCfg.DownloadKey = "messaging-files", bytes.Repeat([]byte{6}, 32)
		up, err := uploads.New(s, clamav.New(fake.Addr()), vascrypto.NewEnvelope(kms), d.Clock, upCfg)
		if err != nil {
			t.Fatal(err)
		}
		d.Uploads = up
	}
}

func postFile(t *testing.T, ticket app.UploadTicket, body []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range ticket.Fields {
		_ = mw.WriteField(k, v)
	}
	fw, err := mw.CreateFormFile("file", "recipients.csv")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(body)
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, ticket.URL, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("upload answered %d", resp.StatusCode)
	}
}

// uploadFile sends body through a signed form, confirms it and runs the
// scan.
func (h harness) uploadFile(t *testing.T, body string) app.Upload {
	t.Helper()
	ctx := context.Background()
	ticket, err := h.svc.CreateUpload(ctx, h.sender, h.tenant, "recipients.csv", "text/csv")
	if err != nil {
		t.Fatal(err)
	}
	if ticket.Upload.Status != "awaiting_upload" || ticket.MaxBytes != 20<<20 || !strings.Contains(ticket.Fields["key"], "quarantine/") {
		t.Fatalf("ticket %+v", ticket)
	}
	postFile(t, ticket, []byte(body))
	if _, err := h.svc.ConfirmUpload(ctx, h.sender, h.tenant, ticket.Upload.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ProcessUploads(ctx, 10); err != nil {
		t.Fatal(err)
	}
	u, err := h.svc.GetUpload(ctx, h.sender, h.tenant, ticket.Upload.ID)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// The file: a name column, numbers in three spellings (one of them twice),
// one that isn't a number, a blank row, an Airtel number (a placeholder
// route) and one that withdrew consent.
const recipientsCSV = "Name;Phone Number\n" +
	"Ada;0700000001\n" +
	"Ben;+254700000002\n" +
	"Ada again;254700000001\n" +
	"Cy;12345\n" +
	";\n" +
	"Di;0733000001\n" +
	"Ed;0700000003\n" +
	"Fay;0700000004\n"

// TestCampaign_FromAnUpload: a recipient file scanned, counted and sent
// to, each row checked as a batch's are, and the file deleted 2 days
// after the campaign expanded it (data model §8).
func TestCampaign_FromAnUpload(t *testing.T) {
	ctx := context.Background()
	var store *objectstore.Store
	h := campaignHarness(t, withUploads(t, &store))
	// The store checks the form's signature against the real time.
	now := time.Now().UTC().Truncate(time.Second)
	h.clk.Set(now)
	h.contacts.Block(reserved(3), "opted_out")

	u := h.uploadFile(t, recipientsCSV)
	if u.Status != "ready" || u.RowsValid == nil || *u.RowsValid != 6 || *u.RowsInvalid != 1 || u.SizeBytes != int64(len(recipientsCSV)) {
		t.Fatalf("upload %+v", u)
	}
	if !u.DeleteAfter.Equal(now.Add(48 * time.Hour)) {
		t.Fatalf("an unused upload goes 2 days after it's ready: %s", u.DeleteAfter)
	}
	key := uploads.FileKey(uploads.Transient, h.tenant, u.ID)
	if _, err := store.Stat(ctx, key); err != nil {
		t.Fatalf("stored: %v", err)
	}
	if _, err := store.Stat(ctx, uploads.QuarantineKey(h.tenant, u.ID)); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("the quarantine copy remains: %v", err)
	}

	req := groupCampaign(uuid.Nil)
	req.Audience, req.AudienceID = domain.AudienceUpload, u.ID
	c := h.create(t, req)
	if got, _ := h.svc.GetUpload(ctx, h.sender, h.tenant, u.ID); !got.DeleteAfter.IsZero() {
		t.Fatal("a campaign's upload still has a deletion date")
	}
	if _, err := h.svc.CreateCampaign(ctx, h.sender, h.tenant, req); !errors.Is(err, app.ErrConflict) {
		t.Fatalf("a second campaign took the same upload: %v", err)
	}

	h.drive(t)
	c = h.campaign(t, c.ID)
	if c.Planned == nil || *c.Planned != 6 || c.Status != "sending" {
		t.Fatalf("%+v", c)
	}
	msgs := h.campaignMessages(t, c.ID)
	want := map[string]string{
		reserved(1): "accepted", reserved(2): "accepted", reserved(4): "accepted",
		"-": "rejected VAL-4020", "+254733000001": "rejected RTE-6001", reserved(3): "rejected CMP-4030",
	}
	if len(msgs) != len(want) {
		t.Fatalf("messages %v", msgs)
	}
	for k, v := range want {
		if msgs[k] != v {
			t.Errorf("%s: %q, want %q", k, msgs[k], v)
		}
	}
	if c.Accepted != 3 || c.Rejected != 3 || c.Recipients != 6 {
		t.Fatalf("counts %+v", c)
	}

	t.Run("the file goes 2 days after expansion", func(t *testing.T) {
		got, _ := h.svc.GetUpload(ctx, h.sender, h.tenant, u.ID)
		if !got.DeleteAfter.Equal(c.ExpandedAt.Add(48 * time.Hour)) {
			t.Fatalf("delete_after %s, expanded %s", got.DeleteAfter, c.ExpandedAt)
		}
		h.clk.Set(got.DeleteAfter.Add(-time.Second))
		if res, err := h.svc.SweepUploads(ctx, 10); err != nil || res.Deleted != 0 {
			t.Fatalf("a second early: %+v %v", res, err)
		}
		h.clk.Set(got.DeleteAfter)
		if res, err := h.svc.SweepUploads(ctx, 10); err != nil || res.Deleted != 1 {
			t.Fatalf("at the time: %+v %v", res, err)
		}
		if _, err := store.Stat(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("the file remains: %v", err)
		}
		if got, _ := h.svc.GetUpload(ctx, h.sender, h.tenant, u.ID); !got.Deleted || got.RowsValid == nil {
			t.Fatalf("%+v", got)
		}
		if res, _ := h.svc.SweepUploads(ctx, 10); res.Deleted != 0 {
			t.Fatal("swept twice")
		}
		if got := h.campaign(t, c.ID); got.Accepted != 3 {
			t.Fatal("the campaign lost its messages with the file")
		}
	})
}

// TestUploads_Refusals: what a recipient file may be, and an upload's
// states.
func TestUploads_Refusals(t *testing.T) {
	ctx := context.Background()
	var store *objectstore.Store
	h := campaignHarness(t, withUploads(t, &store))
	h.clk.Set(time.Now().UTC().Truncate(time.Second)) // the store checks forms against the real time

	for name, c := range map[string]struct {
		body string
		code string
	}{
		"no number column":     {"name,email\nAda,a@example.com\n", "VAL-4022"},
		"two number columns":   {"phone,msisdn\n0700000001,0700000002\n", "VAL-4022"},
		"an image":             {"\x89PNG\r\n\x1a\nxxxx", "VAL-4007"},
		"malware":              {"phone\n" + string(clamd.EICAR()) + "\n", "VAL-4009"},
		"only a header, empty": {"phone\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			u := h.uploadFile(t, c.body)
			if c.code == "" {
				if u.Status != "ready" || *u.RowsValid != 0 {
					t.Fatalf("%+v", u)
				}
				return
			}
			if u.Status != "failed" || u.ReasonCode != c.code {
				t.Fatalf("%+v, want %s", u, c.code)
			}
			if _, err := store.Stat(ctx, uploads.FileKey(uploads.Transient, h.tenant, u.ID)); !errors.Is(err, objectstore.ErrNotFound) && c.code != "VAL-4022" {
				t.Fatalf("a refused file was kept: %v", err)
			}
			req := groupCampaign(uuid.Nil)
			req.Audience, req.AudienceID = domain.AudienceUpload, u.ID
			if _, err := h.svc.CreateCampaign(ctx, h.sender, h.tenant, req); !errors.Is(err, app.ErrConflict) {
				t.Fatalf("a campaign from a failed upload: %v", err)
			}
		})
	}

	t.Run("confirmed twice, or after the form expired", func(t *testing.T) {
		ticket, err := h.svc.CreateUpload(ctx, h.sender, h.tenant, "r.csv", "text/csv")
		if err != nil {
			t.Fatal(err)
		}
		h.clk.Advance(15 * time.Minute)
		if _, err := h.svc.ConfirmUpload(ctx, h.sender, h.tenant, ticket.Upload.ID); !errors.Is(err, app.ErrConflict) {
			t.Fatalf("after the form: %v", err)
		}
		if _, err := h.svc.SweepUploads(ctx, 10); err != nil {
			t.Fatal(err)
		}
		if u, _ := h.svc.GetUpload(ctx, h.sender, h.tenant, ticket.Upload.ID); u.Status != "expired" {
			t.Fatalf("%+v", u)
		}
		h.clk.Set(time.Now().UTC().Truncate(time.Second))
		u := h.uploadFile(t, "phone\n0700000001\n")
		if _, err := h.svc.ConfirmUpload(ctx, h.sender, h.tenant, u.ID); !errors.Is(err, app.ErrConflict) {
			t.Fatalf("twice: %v", err)
		}
	})
	t.Run("who", func(t *testing.T) {
		reader := app.Caller{User: uuid.New(), Session: uuid.New()}
		h.access.Grant(reader.User, h.tenant, app.PermRead)
		if _, err := h.svc.CreateUpload(ctx, reader, h.tenant, "r.csv", "text/csv"); !errors.Is(err, app.ErrPermissionDenied) {
			t.Fatalf("a reader: %v", err)
		}
		u := h.uploadFile(t, "phone\n0700000001\n")
		other := app.Caller{Client: uuid.New(), ClientTenant: uuid.New(), Environment: "live"}
		if _, err := h.svc.GetUpload(ctx, other, other.ClientTenant, u.ID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("another account: %v", err)
		}
		for name, ct := range map[string][2]string{"no name": {"", "text/csv"}, "a PNG": {"r.png", "image/png"}} {
			if _, err := h.svc.CreateUpload(ctx, h.sender, h.tenant, ct[0], ct[1]); !errors.Is(err, app.ErrValidation) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	t.Run("off without storage", func(t *testing.T) {
		plain := campaignHarness(t)
		if _, err := plain.svc.CreateUpload(ctx, plain.sender, plain.tenant, "r.csv", "text/csv"); !errors.Is(err, app.ErrValidation) {
			t.Fatalf("%v", err)
		}
	})
}
