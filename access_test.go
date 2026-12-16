package vora

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAccessChecksReleaseReadConnection(t *testing.T) {
	m, c, ctx := testMediaWithMaxConns(t, 1)
	a := readyAsset(t, m, c, ctx)
	must(t, m.Bind(ctx, a.ID, Reference{"article", "1", "cover"}))
	for _, action := range []string{"read", "refs"} {
		t.Run(action, func(t *testing.T) {
			var checked bool
			m.cfg.Authorizer = conditionalPolicy{allow: func(op Action, target Target) bool {
				if op == Action(action) {
					checked = true
					check, cancel := context.WithTimeout(ctx, time.Second)
					defer cancel()
					if err := m.cfg.DB.Ping(check); err != nil {
						t.Errorf("host cannot query access policy: %v", err)
						return false
					}
				}
				return true
			}}
			if action == "read" {
				page, err := m.List(ctx, AssetQuery{})
				must(t, err)
				if page.Total != 1 {
					t.Error("asset missing")
				}
			} else {
				refs, err := m.References(ctx, a.ID)
				must(t, err)
				if len(refs) != 1 {
					t.Error("reference missing")
				}
			}
			if !checked {
				t.Fatal("missing authorization")
			}
		})
	}
}

func TestListAcrossAuthorizationBatches(t *testing.T) {
	m, c, ctx := testMedia(t)
	a := readyAsset(t, m, c, ctx)
	// Many assets share a timestamp. The second sort key must keep page
	// boundaries stable even if every other asset is hidden.
	_, err := m.cfg.DB.Exec(ctx, `INSERT INTO vora_assets(id,space,owner_id,blob_id,profile,name,source,external_id)
 SELECT lpad(to_hex(i),32,'0'),'space1',(i%2)::text,$1,$2,'same','test',i::text
 FROM generate_series(1,4100) i`, a.blob, m.cfg.Profile)
	must(t, err)
	seen := make(map[string]bool)
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, target Target) bool {
		if action != "read" {
			return true
		}
		if seen[target.AssetID] {
			t.Fatalf("duplicate target %s", target.AssetID)
		}
		seen[target.AssetID] = true
		return target.OwnerID == "0"
	}}
	page, err := m.List(ctx, AssetQuery{Q: "SAME", Kind: KindFile, State: "ready", Offset: 2047, Limit: 10})
	must(t, err)
	if len(seen) != 4100 || page.Total != 2050 || len(page.Items) != 3 {
		t.Fatalf("scanned %d, visible %d, returned %d", len(seen), page.Total, len(page.Items))
	}
	for i, asset := range page.Items {
		if asset.ID != fmt.Sprintf("%032x", 6-2*i) {
			t.Fatalf("unexpected item %d: %s", i, asset.ID)
		}
	}
	clear(seen)
	f := AssetQuery{Q: "SAME", Kind: KindFile, State: "ready", Limit: 10}
	first, err := m.Browse(ctx, f, "")
	must(t, err)
	if len(seen) != 21 || len(first.Items) != 10 || !strings.HasSuffix(first.NextCursor, first.Items[9].ID) {
		t.Fatalf("scanned %d, returned %d, cursor %q", len(seen), len(first.Items), first.NextCursor)
	}
	// Removing the anchor must not make the next page skip or repeat rows.
	_, err = m.cfg.DB.Exec(ctx, "DELETE FROM vora_assets WHERE id=$1", first.Items[9].ID)
	must(t, err)
	clear(seen)
	second, err := m.Browse(ctx, f, first.NextCursor)
	must(t, err)
	if len(second.Items) != 10 || second.Items[0].ID != fmt.Sprintf("%032x", 4080) {
		t.Fatal("cursor failed across equal timestamps after removal")
	}
}

func TestBrowsePermissionsAndEnd(t *testing.T) {
	m, c, ctx := testMediaWithMaxConns(t, 1)
	a := readyAsset(t, m, c, ctx)
	_, err := m.cfg.DB.Exec(ctx, `INSERT INTO vora_assets(id,space,owner_id,blob_id,profile,name,source,external_id)
 SELECT lpad(to_hex(i),32,'0'),'space1',i::text,$1,$2,'clip','test',i::text
 FROM generate_series(1,205) i`, a.blob, m.cfg.Profile)
	must(t, err)
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, target Target) bool {
		return action == "list" || action == "read" && (target.OwnerID == "205" || target.OwnerID == "2")
	}}
	var first, last CursorPage
	request(t, m, ctx, "GET", "/assets?cursor=&limit=1&q=clip", "", 200, &first)
	if len(first.Items) != 1 || first.NextCursor == "" || first.Items[0].ID != fmt.Sprintf("%032x", 205) {
		t.Fatal("missing first page")
	}
	url := "/assets?limit=1&q=clip&cursor=" + first.NextCursor
	request(t, m, ctx, "GET", url, "", 200, &last)
	if len(last.Items) != 1 || last.Items[0].ID != fmt.Sprintf("%032x", 2) || last.NextCursor != "" {
		t.Fatal("hidden candidates changed the last page")
	}
	other := context.WithValue(ctx, who{}, Principal{"space2", "u2"})
	request(t, m, other, "GET", url, "", 200, &last)
	if len(last.Items) != 0 || last.NextCursor != "" {
		t.Fatal("cursor bypassed space filter")
	}
	for _, bad := range []string{"cursor=bad", "cursor=&offset=0", "cursor=&cursor=x"} {
		request(t, m, ctx, "GET", "/assets?"+bad, "", 400, nil)
	}
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, _ Target) bool { return action == "list" }}
	request(t, m, ctx, "GET", url, "", 200, &last)
	if len(last.Items) != 0 || last.NextCursor != "" {
		t.Fatal("cursor bypassed revoked read permission")
	}
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, _ Target) bool { return action == "read" }}
	request(t, m, ctx, "GET", url, "", 403, nil)
}

func TestExpiredReservationsDoNotBlockNewUploads(t *testing.T) {
	for _, quota := range []bool{false, true} {
		t.Run(fmt.Sprint(quota), func(t *testing.T) {
			m, c, ctx := testMedia(t)
			m.cfg.MaxOpenUploads = 1
			u := start(t, m, c, ctx, true)
			_, err := m.SignParts(ctx, u.ID, []int{1})
			must(t, err)
			_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET expires_at=now()-interval '1 hour' WHERE id=$1", u.ID)
			must(t, err)
			if quota {
				m.cfg.SpaceQuotaBytes = u.Size
				ctx = context.WithValue(ctx, who{}, Principal{"space1", "other"})
			}
			next := start(t, m, c, ctx, false)
			got, err := m.Usage(ctx)
			must(t, err)
			if got.ReservedBytes != next.Size {
				t.Fatalf("incorrect reservation: %+v", got)
			}
			var aborts int
			must(t, m.cfg.DB.QueryRow(ctx, "SELECT count(*) FROM vora_jobs WHERE kind='abort'").Scan(&aborts))
			if aborts != 1 {
				t.Fatalf("queued %d aborts", aborts)
			}
			if _, err = m.StartUpload(ctx, UploadRequest{Name: "extra", Size: 1}); err == nil {
				t.Fatal("live reservation bypassed")
			}
		})
	}
}

func TestExpiredRetryIsNotAdvertised(t *testing.T) {
	m, c, ctx := testMedia(t)
	u := start(t, m, c, ctx, false)
	_, err := m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET state='failed',retryable=true,expires_at=now()-interval '1 second' WHERE id=$1", u.ID)
	must(t, err)
	for _, call := range []func(context.Context, string) (Upload, error){m.GetUpload, m.RetryUpload} {
		got, err := call(ctx, u.ID)
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != 410 || got.Retryable {
			t.Fatalf("expected expired session, got %+v, %v", got, err)
		}
	}
}

func TestLockedReservationCannotBeReclaimed(t *testing.T) {
	m, c, ctx := testMedia(t)
	u := start(t, m, c, ctx, true)
	m.cfg.SpaceQuotaBytes = u.Size
	_, err := m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET expires_at=now()-interval '1 second' WHERE id=$1", u.ID)
	must(t, err)
	tx, err := m.cfg.DB.Begin(ctx)
	must(t, err)
	defer tx.Rollback(ctx)
	// A completion has already locked this upload. Other sessions can
	// still see the expired pre-image until that transaction commits.
	_, err = tx.Exec(ctx, "UPDATE vora_uploads SET state='verifying' WHERE id=$1", u.ID)
	must(t, err)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for i := range 2 {
		_, err = m.StartUpload(ctx, UploadRequest{Name: "next", Size: 1})
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Code != "space_full" {
			t.Fatalf("verification reservation lost: %v", err)
		}
		if i == 0 {
			must(t, tx.Commit(ctx))
		}
	}
}

func TestUploadLimitWithSpaceQuota(t *testing.T) {
	m, c, ctx := testMedia(t)
	m.cfg.SpaceQuotaBytes = 10 * int64(len(c.file))
	m.cfg.MaxOpenUploads = 1
	u := start(t, m, c, ctx, false)
	if _, err := m.StartUpload(ctx, UploadRequest{Name: "extra", Size: 1}); !errors.Is(err, errLimit) {
		t.Fatalf("per-owner limit bypassed: %v", err)
	}
	other := context.WithValue(ctx, who{}, Principal{"space1", "second"})
	start(t, m, c, other, false)
	usage, err := m.Usage(ctx)
	must(t, err)
	if usage.ReservedBytes != 2*u.Size {
		t.Fatal(usage)
	}
}

func TestInvalidFieldsAndShortSigningWindow(t *testing.T) {
	m, c, ctx := testMedia(t)
	request(t, m, ctx, "GET", "/assets?q=%00", "", 400, nil)
	request(t, m, ctx, "GET", "/assets?q=%FF", "", 400, nil)
	request(t, m, ctx, "GET", "/assets/%00", "", 404, nil)
	request(t, m, ctx, "GET", "/uploads/%00", "", 404, nil)
	u := start(t, m, c, ctx, true)
	_, err := m.cfg.DB.Exec(ctx, "UPDATE vora_uploads SET expires_at=now()+interval '900 milliseconds' WHERE id=$1", u.ID)
	must(t, err)
	request(t, m, ctx, "POST", "/uploads/"+u.ID+"/parts", `{"numbers":[1]}`, 410, nil)
}
