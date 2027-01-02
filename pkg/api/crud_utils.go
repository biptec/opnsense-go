package api

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/biptec/opnsense-go/pkg/errs"
)

func resourceWrap[K any](monad string, resource K) map[string]K {
	return map[string]K{
		monad: resource,
	}
}

func resourceUnwrap[K any](monad string, resource K, reqData map[string]json.RawMessage) error {
	wrapped, ok := reqData[monad]
	if !ok || len(wrapped) == 0 {
		// Upstream returned 200 but the response did not include the
		// configured monad — treat as not-found.
		return errs.NewNotFoundError()
	}

	if err := json.Unmarshal(wrapped, resource); err != nil {
		return err
	}

	return nil
}

func optionalReconfigureBody(metadata map[string]interface{}) any {
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}

func set[K any](c *Client, ctx context.Context, opts ReqOpts, resource *K, endpoint Endpoint) (string, error) {
	// Since the OPNsense controller has to be reconfigured after every change, locking the mutex prevents
	// the API from being written to while it's reconfiguring, which results in data loss.
	if err := GlobalMutexKV.Lock(clientMutexKey, ctx); err != nil {
		return "", err
	}
	defer GlobalMutexKV.Unlock(clientMutexKey, ctx)
	c.invalidateInventory()
	defer c.invalidateInventory()

	// Wrap resource
	wrapped := resourceWrap(opts.Monad, resource)

	// Make request to OPNsense
	respJson := &addResp{}
	err := c.doEndpointRequest(ctx, endpoint, wrapped, respJson)
	if err != nil {
		return "", err
	}

	// Validate result
	if respJson.Result != "saved" {
		return "", fmt.Errorf("resource not changed. result: %s. errors: %s", respJson.Result, respJson.Validations)
	}

	// Reconfigure (i.e. restart) the OPNsense service. Controllers may
	// return optional scope metadata so unrelated interfaces/services stay untouched.
	// Keep the historical empty request body when no metadata was returned: a nil
	// map converted directly to `any` would otherwise be encoded as JSON `null`.
	err = c.ReconfigureServiceWithBody(ctx, opts.Reconfigure, optionalReconfigureBody(respJson.Reconfigure))
	if err != nil {
		return respJson.UUID, err
	}

	return respJson.UUID, nil
}

func get(c *Client, ctx context.Context, endpoint Endpoint) (map[string]json.RawMessage, error) {
	// Get generic data
	var reqData map[string]json.RawMessage
	var body any
	if endpoint.Method == "POST" {
		// Some OPNsense MVC actions require syntactically valid JSON even
		// when the request has no logical body.
		body = map[string]any{}
	}

	// Make request to OPNsense
	err := c.doEndpointRequest(ctx, endpoint, body, &reqData)

	// Handle request errors
	if err != nil {
		switch err.(type) {
		case *json.UnmarshalTypeError:
			// Handle unmarshal error (means ID is invalid, or was deleted upstream)
			return nil, errs.NewNotFoundError()
		}
		return nil, err
	}

	return reqData, err
}

func Add[K any](c *Client, ctx context.Context, opts ReqOpts, resource *K) (string, error) {
	return set(c, ctx, opts, resource, opts.Create)
}

func Update[K any](c *Client, ctx context.Context, opts ReqOpts, resource *K, id string) error {
	_, err := set(c, ctx, opts, resource, opts.Update.WithPathSegment(id))
	return err
}

func Get[K any](c *Client, ctx context.Context, opts ReqOpts, resource *K, id string) (*K, error) {
	// Get resource data
	reqData, err := get(c, ctx, opts.Read.WithPathSegment(id))
	if err != nil {
		return nil, err
	}

	// Unwrap json
	err = resourceUnwrap(opts.Monad, resource, reqData)
	if err != nil {
		return nil, err
	}

	return resource, nil
}

func GetFilter[K any](c *Client, ctx context.Context, opts ReqOpts, resource *K, key string) (*K, error) {
	// Get resource data
	reqData, err := get(c, ctx, opts.Read)
	if err != nil {
		return nil, err
	}

	// Find key in returned list
	for i := range reqData {
		if i == key {
			if err := json.Unmarshal(reqData[i], resource); err != nil {
				return nil, err
			}
			return resource, nil
		}
	}

	// If loop exits without match, key doesn't exist in list
	return nil, errs.NewNotFoundError()
}

func GetAll[K any](c *Client, ctx context.Context, opts ReqOpts, resources []K) ([]K, error) {
	// Get resource data
	reqData, err := get(c, ctx, opts.Read)
	if err != nil {
		return nil, err
	}

	// Find key in returned list
	for key := range reqData {
		r := new(K)
		if err := json.Unmarshal(reqData[key], r); err != nil {
			return nil, err
		}

		resources = append(resources, *r)
	}

	if len(resources) == 0 {
		// If no resources returned, exit with NotFound error
		return nil, errs.NewNotFoundError()
	}

	return resources, nil
}

func Delete(c *Client, ctx context.Context, opts ReqOpts, id string) error {
	// Since the OPNsense controller has to be reconfigured after every change, locking the mutex prevents
	// the API from being written to while it's reconfiguring, which results in data loss.
	if err := GlobalMutexKV.Lock(clientMutexKey, ctx); err != nil {
		return err
	}
	defer GlobalMutexKV.Unlock(clientMutexKey, ctx)
	c.invalidateInventory()
	defer c.invalidateInventory()

	respJson := &deleteResp{}
	endpoint := opts.Delete.WithPathSegment(id)
	err := c.doEndpointRequest(ctx, endpoint, nil, respJson)
	if err != nil {
		return err
	}

	// Validate that override was deleted
	if respJson.Result != "deleted" {
		return fmt.Errorf("resource not deleted. result: %s", respJson.Result)
	}

	// Reconfigure (i.e. restart) the OPNsense service. Controllers may
	// return optional scope metadata so unrelated interfaces/services stay untouched.
	// Preserve the legacy empty POST when the delete response has no metadata.
	err = c.ReconfigureServiceWithBody(ctx, opts.Reconfigure, optionalReconfigureBody(respJson.Reconfigure))
	if err != nil {
		return err
	}

	return nil
}
