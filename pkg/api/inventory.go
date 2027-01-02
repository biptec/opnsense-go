package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sync"
)

type statusError int

func (e statusError) Error() string {
	return fmt.Sprintf("status code non-200; status code %d", int(e))
}

type inventoryCache struct {
	mu      sync.Mutex
	epoch   uint64
	entries map[Endpoint]*inventory
}

// Each entry is immutable after ready closes. Only overlapping callers share
// a request. Even the next sequential read must validate the server revision.
type inventory struct {
	ready      chan struct{}
	revision   string
	rows       map[string]json.RawMessage
	individual bool
	err        error
}

// Detach in-flight reads as well as completed snapshots. A read that was
// racing a write must not republish a pre-write revision on completion.
func (c *Client) invalidateInventory() {
	c.inventory.mu.Lock()
	c.inventory.epoch++
	c.inventory.entries = nil
	c.inventory.mu.Unlock()
}

var revisionRE = regexp.MustCompile("^[0-9a-f]{64}$")
var uuidRE = regexp.MustCompile("^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")

func (i *inventory) fetch(ctx context.Context, c *Client, endpoint Endpoint, previous *inventory) error {
	if previous != nil && previous.revision != "" {
		endpoint = endpoint.WithPathSegment(previous.revision)
	}
	var reply struct {
		Revision   string            `json:"revision"`
		Unchanged  bool              `json:"unchanged"`
		Individual bool              `json:"individual"`
		Total      *int              `json:"total"`
		Rows       []json.RawMessage `json:"rows"`
	}
	err := c.doEndpointRequest(ctx, endpoint, nil, &reply)
	if errors.Is(err, statusError(http.StatusNotFound)) || errors.Is(err, statusError(http.StatusMethodNotAllowed)) {
		i.individual = true
		return nil
	}
	if err != nil {
		return err
	}
	if reply.Individual {
		i.individual = true
		return nil
	}
	if !revisionRE.MatchString(reply.Revision) {
		return errors.New("missing or invalid inventory revision")
	}
	if reply.Unchanged {
		if previous == nil || previous.revision != reply.Revision || reply.Rows != nil || reply.Total != nil {
			return errors.New("unverified inventory revision")
		}
		i.revision, i.rows = previous.revision, previous.rows
		return nil
	}
	if reply.Rows == nil || reply.Total == nil || *reply.Total != len(reply.Rows) {
		return errors.New("incomplete inventory")
	}
	rows := make(map[string]json.RawMessage, len(reply.Rows))
	for _, row := range reply.Rows {
		var key struct {
			UUID string `json:"uuid"`
		}
		if json.Unmarshal(row, &key) != nil || !uuidRE.MatchString(key.UUID) || rows[key.UUID] != nil {
			return errors.New("invalid or duplicate inventory UUID")
		}
		rows[key.UUID] = row
	}
	i.revision, i.rows = reply.Revision, rows
	return nil
}

// InventoryItem resolves a revisioned MVC inventory row. A nil row requests
// an authoritative individual read, never removal of a missing resource.
func (c *Client) InventoryItem(ctx context.Context, endpoint Endpoint, id string) (json.RawMessage, error) {
	if endpoint.Method != http.MethodGet {
		return nil, errors.New("inventory requires GET")
	}
	if !uuidRE.MatchString(id) {
		return nil, nil
	}
	cache := &c.inventory
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cache.mu.Lock()
		if cache.entries == nil {
			cache.entries = make(map[Endpoint]*inventory)
		}
		epoch := cache.epoch
		current := cache.entries[endpoint]
		leader := current == nil
		if current != nil {
			select {
			case <-current.ready:
				if current.individual {
					cache.mu.Unlock()
					return nil, nil
				}
				leader = true
			default:
			}
		}
		prior := current
		if leader {
			current = &inventory{ready: make(chan struct{})}
			cache.entries[endpoint] = current
		}
		cache.mu.Unlock()
		if leader {
			current.err = current.fetch(ctx, c, endpoint, prior)
			close(current.ready)
		} else {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-current.ready:
			}
		}
		cache.mu.Lock()
		// Other conditional readers may already have started. Only a write
		// (epoch change) invalidates an otherwise coherent response.
		invalidated := cache.epoch != epoch
		cache.mu.Unlock()
		if invalidated || (!leader && (errors.Is(current.err, context.Canceled) || errors.Is(current.err, context.DeadlineExceeded))) {
			continue
		}
		if current.err != nil {
			return nil, current.err
		}
		return append(json.RawMessage(nil), current.rows[id]...), nil
	}
}
