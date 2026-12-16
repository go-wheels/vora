package vora

import "context"

// Action identifies the permission the host must check. Deny unknown actions.
type Action string

const (
	ActionUpload    Action = "upload"
	ActionUsage     Action = "usage"
	ActionList      Action = "list"
	ActionRead      Action = "read"
	ActionUpdate    Action = "update"
	ActionReuse     Action = "reuse"
	ActionRefs      Action = "refs"
	ActionBind      Action = "bind"
	ActionUnbind    Action = "unbind"
	ActionPlay      Action = "play"
	ActionCover     Action = "cover"
	ActionDownload  Action = "download"
	ActionOffline   Action = "offline"
	ActionPublish   Action = "publish"
	ActionTrash     Action = "trash"
	ActionRestore   Action = "restore"
	ActionPurge     Action = "purge"
	ActionRetry     Action = "retry"
	ActionTranscode Action = "transcode"
)

// Principal identifies a user within a trusted space.
type Principal struct{ Space, ID string }

// Target is empty for space-wide checks. Reference is set only for a specific binding.
type Target struct {
	AssetID, OwnerID string
	Reference        *Reference
}

// Authorizer must use trusted host identity, never raw request fields.
// Vora releases its own connections before calling the host. WithTx callers
// already own a transaction. Preload permissions when using a shared pool.
type Authorizer interface {
	Principal(context.Context) (Principal, error)
	Allow(context.Context, Principal, Action, Target) bool
}

func (m *Media) principal(ctx context.Context) (Principal, error) {
	p, err := m.cfg.Authorizer.Principal(ctx)
	if err != nil || !validText(p.Space, 256) || !validText(p.ID, 256) {
		return Principal{}, errForbidden
	}
	return p, nil
}
func (m *Media) allowed(ctx context.Context, p Principal, action Action, t Target) bool {
	return m.cfg.Authorizer.Allow(ctx, p, action, t)
}
