package vora_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-wheels/vora"
)

type identityKey struct{}
type ownerPolicy struct{}

func (ownerPolicy) Principal(ctx context.Context) (vora.Principal, error) {
	p, ok := ctx.Value(identityKey{}).(vora.Principal)
	if !ok {
		return vora.Principal{}, errors.New("sign in required")
	}
	return p, nil
}

func (ownerPolicy) Allow(_ context.Context, p vora.Principal, action vora.Action, t vora.Target) bool {
	switch action {
	case vora.ActionUpload, vora.ActionList:
		return true
	case vora.ActionRead, vora.ActionPlay, vora.ActionCover:
		return t.OwnerID == p.ID
	default:
		return false
	}
}

func ExampleAuthorizer() {
	// Authentication middleware supplies both values after verifying membership.
	ctx := context.WithValue(context.Background(), identityKey{}, vora.Principal{Space: "team", ID: "alice"})
	var policy vora.Authorizer = ownerPolicy{}
	p, err := policy.Principal(ctx)
	if err != nil {
		panic(err)
	}
	asset := vora.Target{AssetID: "example", OwnerID: "alice"}
	fmt.Println(policy.Allow(ctx, p, vora.ActionPlay, asset))
	fmt.Println(policy.Allow(ctx, p, vora.ActionDownload, asset))
	// Output:
	// true
	// false
}
