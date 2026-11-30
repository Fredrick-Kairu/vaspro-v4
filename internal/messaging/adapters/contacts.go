package adapters

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	contactsv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/contacts/v1"
)

// Contacts is what messaging asks contacts (task 7.4, data model §10,
// §11): may these numbers get this message.
type Contacts interface {
	// CheckConsent answers each number in order, for SMS and the
	// purpose.
	CheckConsent(ctx context.Context, tenant uuid.UUID, purpose string, numbers []string) ([]Consent, error)
	// CountAudience counts a group's or segment's contacts that consent
	// allows for SMS and the purpose (task 7.11).
	CountAudience(ctx context.Context, tenant uuid.UUID, a Audience, purpose string) (int64, error)
	// ExpandAudience streams them in pages from cursor ("" for the
	// first), consent applied.
	ExpandAudience(ctx context.Context, tenant uuid.UUID, a Audience, purpose, cursor string, pageSize int) (AudienceStream, error)
}

var (
	// ErrAudienceNotFound: no such group or segment in the account
	// (contacts' NOT_FOUND).
	ErrAudienceNotFound = errors.New("contacts: no such group or segment")
	// ErrAudienceInvalid: a segment naming an attribute or group deleted
	// since (contacts' FAILED_PRECONDITION).
	ErrAudienceInvalid = errors.New("contacts: the segment can't be used")
)

// Audience is a contacts group or segment: exactly one is set.
type Audience struct {
	GroupID, SegmentID uuid.UUID
}

// AudiencePage is one page: the numbers allowed (E.164), how many were
// blocked by reason, and where the next page starts ("" on the last).
type AudiencePage struct {
	Numbers []string
	Blocked map[string]int64
	Next    string
	Last    bool
}

// AudienceStream reads an audience's pages until one is Last; Next after
// that is io.EOF. Close ends it early.
type AudienceStream interface {
	Next() (AudiencePage, error)
	Close()
}

// Consent is contacts' answer for one number. Reason is suppressed,
// opted_out, no_consent or invalid_number when not allowed.
type Consent struct {
	Number  string
	Allowed bool
	Reason  string
}

// consentBatch is the most numbers contacts answers in one call (6.5).
const consentBatch = 10_000

// GRPCContacts is Contacts over contacts' gRPC API.
type GRPCContacts struct {
	client contactsv1.ContactsServiceClient
	conn   *gogrpc.ClientConn
	batch  int
}

var _ Contacts = (*GRPCContacts)(nil)

// DialContacts connects lazily.
func DialContacts(addr string) (*GRPCContacts, error) {
	conn, err := gogrpc.NewClient(addr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing contacts at %s: %w", addr, err)
	}
	return NewGRPCContacts(conn), nil
}

// NewGRPCContacts uses an existing connection.
func NewGRPCContacts(conn *gogrpc.ClientConn) *GRPCContacts {
	return &GRPCContacts{client: contactsv1.NewContactsServiceClient(conn), conn: conn, batch: consentBatch}
}

// Close closes the connection.
func (c *GRPCContacts) Close() error { return c.conn.Close() }

// CheckConsent implements Contacts, in calls of at most 10,000 numbers.
func (c *GRPCContacts) CheckConsent(ctx context.Context, tenant uuid.UUID, purpose string, numbers []string) ([]Consent, error) {
	out := make([]Consent, 0, len(numbers))
	for start := 0; start < len(numbers); start += c.batch {
		part := numbers[start:min(start+c.batch, len(numbers))]
		resp, err := c.client.CheckConsent(ctx, &contactsv1.CheckConsentRequest{
			TenantId: tenant.String(), Channel: "sms", Purpose: purpose, Numbers: part,
		})
		if err != nil {
			return nil, fmt.Errorf("adapters: checking consent: %w", err)
		}
		if len(resp.GetAnswers()) != len(part) {
			return nil, fmt.Errorf("adapters: contacts answered %d of %d numbers", len(resp.GetAnswers()), len(part))
		}
		for _, a := range resp.GetAnswers() {
			out = append(out, Consent{Number: a.GetNumber(), Allowed: a.GetAllowed(), Reason: a.GetReason()})
		}
	}
	return out, nil
}

// CountAudience implements Contacts.
func (c *GRPCContacts) CountAudience(ctx context.Context, tenant uuid.UUID, a Audience, purpose string) (int64, error) {
	req := &contactsv1.CountAudienceRequest{TenantId: tenant.String(), Channel: "sms", Purpose: purpose}
	if a.GroupID != uuid.Nil {
		req.Audience = &contactsv1.CountAudienceRequest_GroupId{GroupId: a.GroupID.String()}
	} else {
		req.Audience = &contactsv1.CountAudienceRequest_SegmentId{SegmentId: a.SegmentID.String()}
	}
	resp, err := c.client.CountAudience(ctx, req)
	if err != nil {
		return 0, audienceError("counting the audience", err)
	}
	return resp.GetAllowed(), nil
}

// ExpandAudience implements Contacts.
func (c *GRPCContacts) ExpandAudience(ctx context.Context, tenant uuid.UUID, a Audience, purpose, cursor string, pageSize int) (AudienceStream, error) {
	req := &contactsv1.ExpandAudienceRequest{
		TenantId: tenant.String(), Channel: "sms", Purpose: purpose, Cursor: cursor,
		PageSize: int32(pageSize), //nolint:gosec // G115: a configured page of at most 5,000
	}
	if a.GroupID != uuid.Nil {
		req.Audience = &contactsv1.ExpandAudienceRequest_GroupId{GroupId: a.GroupID.String()}
	} else {
		req.Audience = &contactsv1.ExpandAudienceRequest_SegmentId{SegmentId: a.SegmentID.String()}
	}
	ctx, cancel := context.WithCancel(ctx)
	stream, err := c.client.ExpandAudience(ctx, req)
	if err != nil {
		cancel()
		return nil, audienceError("expanding the audience", err)
	}
	return &grpcAudience{stream: stream, cancel: cancel}, nil
}

type grpcAudience struct {
	stream gogrpc.ServerStreamingClient[contactsv1.ExpandAudienceResponse]
	cancel context.CancelFunc
	done   bool
}

func (g *grpcAudience) Next() (AudiencePage, error) {
	if g.done {
		return AudiencePage{}, io.EOF
	}
	resp, err := g.stream.Recv()
	if err != nil {
		return AudiencePage{}, audienceError("expanding the audience", err)
	}
	page := AudiencePage{Blocked: resp.GetBlocked(), Next: resp.GetNextCursor(), Last: resp.GetLast()}
	for _, r := range resp.GetRecipients() {
		page.Numbers = append(page.Numbers, r.GetNumber())
	}
	g.done = page.Last
	return page, nil
}

func (g *grpcAudience) Close() { g.cancel() }

func audienceError(what string, err error) error {
	switch status.Code(err) {
	case codes.NotFound:
		return fmt.Errorf("adapters: %s: %w", what, ErrAudienceNotFound)
	case codes.FailedPrecondition:
		return fmt.Errorf("adapters: %s: %w", what, ErrAudienceInvalid)
	}
	return fmt.Errorf("adapters: %s: %w", what, err)
}
