package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/biptec/opnsense-go/pkg/api"
	"github.com/biptec/opnsense-go/pkg/errs"
	"github.com/biptec/opnsense-go/pkg/firewall"
)

const inventoryID = "7c20c21e-b4ca-473e-a668-f34ecb223d2c"
const inventoryPath = "/api/firewall/filter/getRules"

var revision = strings.Repeat("a", 64)

func inventoryResponse(rev, description string) string {
	return fmt.Sprintf(`{"revision":%q,"total":1,"rows":[{"uuid":%q,"rule":{"enabled":"1","action":{"pass":{"selected":1}},"direction":"in","description":%q}}]}`, rev, inventoryID, description)
}
func clientForInventory(t *testing.T, handler http.HandlerFunc) *firewall.Controller {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &firewall.Controller{Api: api.NewClient(api.Options{Uri: srv.URL, MaxRetries: -1})}
}

func TestInventoryConditionalReadAndWrite(t *testing.T) {
	var calls atomic.Int32
	c := clientForInventory(t, func(w http.ResponseWriter, r *http.Request) {
		path := inventoryPath
		body := inventoryResponse(revision, "first")
		switch n := calls.Add(1); n {
		case 1:
		case 2:
			path += "/" + revision
			body = fmt.Sprintf(`{"revision":%q,"unchanged":true}`, revision)
		case 3:
			path += "/" + revision
			body = inventoryResponse(strings.Repeat("b", 64), "external")
		case 4:
			path = "/api/firewall/filter/setRule/" + inventoryID
			body = `{"result":"saved"}`
		case 5:
			path = "/api/firewall/filter/apply"
			body = `{"status":"ok"}`
		case 6:
			body = inventoryResponse(strings.Repeat("c", 64), "after write")
		default:
			t.Errorf("unexpected request %d", n)
		}
		if r.URL.Path != path {
			t.Errorf("path %s want %s", r.URL.Path, path)
		}
		fmt.Fprint(w, body)
	})
	ctx := context.Background()
	for i, want := range []string{"first", "first", "external", "after write"} {
		if i == 3 {
			if err := c.UpdateFilter(ctx, inventoryID, &firewall.Filter{}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := c.GetFilterForRefresh(ctx, inventoryID)
		if err != nil || got.Description != want || got.Action != "pass" {
			t.Fatalf("read %d: %+v %v", i, got, err)
		}
		got.Description = "mutated by caller"
	}
}

func TestInventoryFallbackRequiresIndividualRead(t *testing.T) {
	for _, mode := range []string{"legacy", "large", "missing"} {
		t.Run(mode, func(t *testing.T) {
			var direct atomic.Int32
			c := clientForInventory(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case inventoryPath:
					switch mode {
					case "legacy":
						http.NotFound(w, r)
					case "large":
						fmt.Fprint(w, `{"individual":true}`)
					case "missing":
						fmt.Fprintf(w, `{"revision":%q,"total":0,"rows":[]}`, revision)
					}
				case "/api/firewall/filter/getRule/" + inventoryID:
					direct.Add(1)
					fmt.Fprint(w, `{"rule":{"description":"confirmed"}}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			})
			rule, err := c.GetFilterForRefresh(context.Background(), inventoryID)
			if err != nil || rule.Description != "confirmed" || direct.Load() != 1 {
				t.Fatalf("fallback: %+v %v", rule, err)
			}
		})
	}
}

func TestInventoryErrorsNeverDetach(t *testing.T) {
	valid := inventoryResponse(revision, "rule")
	for _, body := range []string{"403", "[]", "{}", `{"unchanged":true}`, strings.Replace(valid, `"total":1`, `"total":2`, 1), strings.Replace(valid, inventoryID, "", 1), strings.Replace(valid, `"rule"`, `"bad"`, 1), strings.Replace(valid, `"enabled"`, `"partial"`, 1), fmt.Sprintf(`{"revision":%q,"total":2,"rows":[{"uuid":%q},{"uuid":%q}]}`, revision, inventoryID, inventoryID)} {
		c := clientForInventory(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != inventoryPath {
				t.Error("unexpected fallback")
			}
			if body == "403" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			fmt.Fprint(w, body)
		})
		_, err := c.GetFilterForRefresh(context.Background(), inventoryID)
		var missing *errs.NotFoundError
		if err == nil || errors.As(err, &missing) {
			t.Fatalf("unsafe result for %q: %v", body, err)
		}
	}
}

func TestInventoryConcurrentInvalidation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c := clientForInventory(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			fmt.Fprint(w, `{"status":"ok"}`)
			return
		}
		if calls.Add(1) == 1 {
			close(started)
			<-release
			fmt.Fprint(w, inventoryResponse(revision, "stale"))
			return
		}
		if r.URL.Path != inventoryPath {
			t.Errorf("stale validator %s", r.URL.Path)
		}
		fmt.Fprint(w, inventoryResponse(strings.Repeat("b", 64), "fresh"))
	})
	ctx := context.Background()
	done := make(chan error, 1)
	go func() {
		rule, err := c.GetFilterForRefresh(ctx, inventoryID)
		if err == nil && rule.Description != "fresh" {
			err = errors.New("stale inventory survived reconfigure")
		}
		done <- err
	}()
	<-started
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.GetFilterForRefresh(cancelled, inventoryID); !errors.Is(err, context.Canceled) {
		t.Error("ignored cancellation")
	}
	err := c.Client().ReconfigureService(ctx, firewall.FilterOpts.Reconfigure)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("missing fresh inventory")
	}
}

// Signal only when the follower actually waits on the shared request.
type inventoryWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *inventoryWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestInventorySharesOnlyOverlappingReads(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c := clientForInventory(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		fmt.Fprint(w, inventoryResponse(revision, "current"))
	})
	result := make(chan error, 2)
	read := func(ctx context.Context) {
		r, err := c.GetFilterForRefresh(ctx, inventoryID)
		if err == nil && r.Description != "current" {
			err = errors.New("incorrect snapshot")
		}
		result <- err
	}
	go read(context.Background())
	<-started
	waiter := &inventoryWaitContext{Context: context.Background(), waiting: make(chan struct{})}
	go read(waiter)
	<-waiter.waiting
	close(release)
	for range 2 {
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("overlapping refreshes made %d requests", calls.Load())
	}
}
