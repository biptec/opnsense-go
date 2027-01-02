package firewall

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/biptec/opnsense-go/pkg/api"
)

// GetFilterForRefresh shares complete MVC rule maps during a refresh.
// Search rows are display data and cannot replace getRule. An inventory
// miss must still go through getRule before a caller can detach state.
func (c *Controller) GetFilterForRefresh(ctx context.Context, id string) (*Filter, error) {
	endpoint := api.Endpoint{Path: "/firewall/filter/getRules", Method: "GET"}
	row, err := c.Client().InventoryItem(ctx, endpoint, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return c.GetFilter(ctx, id)
	}
	var item struct {
		Rule *Filter `json:"rule"`
	}
	if err := json.Unmarshal(row, &item); err != nil {
		return nil, err
	}
	if item.Rule == nil || (item.Rule.Enabled != "1" && item.Rule.Enabled != "0") || item.Rule.Action == "" || item.Rule.Direction == "" {
		return nil, errors.New("incomplete firewall rule inventory row")
	}
	return item.Rule, nil
}
