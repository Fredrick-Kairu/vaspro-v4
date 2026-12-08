package adapters

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	identityv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/identity/v1"
)

// ErrNoUser: identity has no such user.
var ErrNoUser = errors.New("adapters: no such user")

// Identity is what billing asks identity: whether a user is staff and
// whether a session's step-up is fresh (plans' maker-checker, the
// profile's billing email and auto-pay, OQ-49), and a user's email (a
// new profile's billing email when the account gave none).
type Identity interface {
	IsStaff(ctx context.Context, userID uuid.UUID) (bool, error)
	IsStepUpFresh(ctx context.Context, userID, sessionID uuid.UUID) (bool, error)
	UserEmail(ctx context.Context, userID uuid.UUID) (string, error)
	// IsFinanceLead: a staff member who may approve a credit note at or
	// above the pack's threshold (task 9.9, OQ-18's rule).
	IsFinanceLead(ctx context.Context, userID uuid.UUID) (bool, error)
	// StaffByEmail finds a staff member by email (the ops CLI, task
	// 9.10a); anyone else is ErrNotStaff.
	StaffByEmail(ctx context.Context, email string) (uuid.UUID, error)
}

// ErrNotStaff: the email isn't a staff member's.
var ErrNotStaff = errors.New("adapters: not a staff member")

// GRPCIdentity is Identity over identity's gRPC API.
type GRPCIdentity struct {
	client identityv1.IdentityServiceClient
	conn   *gogrpc.ClientConn
}

// DialIdentity connects lazily to identity's gRPC API at addr.
func DialIdentity(addr string) (*GRPCIdentity, error) {
	conn, err := gogrpc.NewClient(addr, gogrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("adapters: dialing identity at %s: %w", addr, err)
	}
	return &GRPCIdentity{client: identityv1.NewIdentityServiceClient(conn), conn: conn}, nil
}

func (g *GRPCIdentity) IsStaff(ctx context.Context, userID uuid.UUID) (bool, error) {
	resp, err := g.client.IsStaff(ctx, &identityv1.IsStaffRequest{UserId: userID.String()})
	if err != nil {
		return false, fmt.Errorf("adapters: checking staff: %w", err)
	}
	return resp.GetIsStaff(), nil
}

func (g *GRPCIdentity) IsStepUpFresh(ctx context.Context, userID, sessionID uuid.UUID) (bool, error) {
	resp, err := g.client.IsStepUpFresh(ctx, &identityv1.IsStepUpFreshRequest{SessionId: sessionID.String(), UserId: userID.String()})
	if err != nil {
		return false, fmt.Errorf("adapters: checking step-up: %w", err)
	}
	return resp.GetFresh(), nil
}

func (g *GRPCIdentity) IsFinanceLead(ctx context.Context, userID uuid.UUID) (bool, error) {
	resp, err := g.client.IsStaff(ctx, &identityv1.IsStaffRequest{UserId: userID.String()})
	if err != nil {
		return false, fmt.Errorf("adapters: checking a finance lead: %w", err)
	}
	return resp.GetIsStaff() && resp.GetFinanceLead(), nil
}

func (g *GRPCIdentity) StaffByEmail(ctx context.Context, email string) (uuid.UUID, error) {
	resp, err := g.client.GetStaffByEmail(ctx, &identityv1.GetStaffByEmailRequest{Email: email})
	switch status.Code(err) {
	case codes.NotFound, codes.InvalidArgument:
		return uuid.Nil, ErrNotStaff
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("adapters: looking up staff: %w", err)
	}
	return uuid.Parse(resp.GetUserId())
}

// UserEmail returns ErrNoUser when identity doesn't know the user.
func (g *GRPCIdentity) UserEmail(ctx context.Context, userID uuid.UUID) (string, error) {
	resp, err := g.client.GetUsers(ctx, &identityv1.GetUsersRequest{UserIds: []string{userID.String()}})
	if err != nil {
		return "", fmt.Errorf("adapters: reading a user: %w", err)
	}
	for _, u := range resp.GetUsers() {
		if u.GetUserId() == userID.String() {
			return u.GetEmail(), nil
		}
	}
	return "", ErrNoUser
}

// Close closes the connection.
func (g *GRPCIdentity) Close() error { return g.conn.Close() }
