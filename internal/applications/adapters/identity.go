package adapters

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	identityv1 "github.com/Fredrick-Kairu/vaspro-v4/proto/identity/v1"
)

// Identity is what applications asks identity (task 10.4): whether a user
// is VASPRO staff, asked on every staff call, and whether a session's
// step-up is fresh (rejecting, suspending or expiring an item); and a
// user's email and name for the notification emails (task 10.6), never
// stored by applications.
type Identity interface {
	IsStaff(ctx context.Context, userID uuid.UUID) (bool, error)
	IsStepUpFresh(ctx context.Context, userID, sessionID uuid.UUID) (bool, error)
	User(ctx context.Context, userID uuid.UUID) (User, error)
}

// User is a user's email and name.
type User struct {
	Email    string
	FullName string
}

// ErrNoUser: identity doesn't know the ID as a user (an API client's, say).
var ErrNoUser = errors.New("adapters: no such user")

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

// User returns ErrNoUser for an ID identity doesn't know as a user and
// wraps every other failure.
func (g *GRPCIdentity) User(ctx context.Context, userID uuid.UUID) (User, error) {
	resp, err := g.client.GetUsers(ctx, &identityv1.GetUsersRequest{UserIds: []string{userID.String()}})
	if err != nil {
		return User{}, fmt.Errorf("adapters: reading a user: %w", err)
	}
	for _, u := range resp.GetUsers() {
		if u.GetUserId() == userID.String() {
			return User{Email: u.GetEmail(), FullName: u.GetFullName()}, nil
		}
	}
	return User{}, ErrNoUser
}

// Close closes the connection.
func (g *GRPCIdentity) Close() error { return g.conn.Close() }
