package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

const (
	clientMaxBackoff     = 30 * time.Second
	clientMinBackoff     = time.Second
	clientMaxRetries     = 4
	clientRequestTimeout = 120
)

var clientMutexKey = "OPNSENSE"

type Client struct {
	beforeWrite    func(context.Context) error
	inventory      inventoryCache
	client         *retryablehttp.Client
	opts           Options
	requestTimeout time.Duration
}

type Options struct {
	Uri           string
	APIKey        string
	APISecret     string
	AllowInsecure bool

	// Retries
	MaxBackoff     int64
	MinBackoff     int64
	MaxRetries     int64
	RequestTimeout int64

	Logger *log.Logger
}

func NewClient(options Options) *Client {
	httpClient := retryablehttp.NewClient()
	httpClient.ErrorHandler = exhaustedRetries
	// Keep the client silent by default. Callers may supply a logger, but
	// request and response bodies are never logged because OPNsense payloads
	// frequently contain API keys, private keys and other credentials.
	if options.Logger != nil {
		httpClient.Logger = options.Logger
	} else {
		httpClient.Logger = nil
	}
	requestTimeout := int64(clientRequestTimeout)
	if options.RequestTimeout > 0 {
		requestTimeout = options.RequestTimeout
	}
	client := &Client{
		client:         httpClient,
		opts:           options,
		requestTimeout: time.Duration(requestTimeout) * time.Second,
	}

	// Configure HTTP client
	client.client.HTTPClient.Transport = &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		TLSClientConfig: &tls.Config{InsecureSkipVerify: options.AllowInsecure},
	}

	//   Set defaults for retries
	client.client.RetryWaitMax = clientMaxBackoff
	client.client.RetryWaitMin = clientMinBackoff
	client.client.RetryMax = clientMaxRetries

	//   Override defaults for retries, if set
	if options.MaxBackoff != 0 {
		client.client.RetryWaitMax = time.Duration(options.MaxBackoff) * time.Second
	}
	if options.MinBackoff != 0 {
		client.client.RetryWaitMin = time.Duration(options.MinBackoff) * time.Second
	}
	if options.MaxRetries != 0 {
		client.client.RetryMax = int(options.MaxRetries)
	}

	return client
}

// exhaustedRetries reports the last status without logging response data.
func exhaustedRetries(resp *http.Response, err error, attempts int) (*http.Response, error) {
	if resp != nil {
		if resp.Body != nil {
			resp.Body.Close()
		}
		if err == nil {
			err = statusError(resp.StatusCode)
		}
	}
	if err == nil {
		err = errors.New("no API response")
	}
	return nil, fmt.Errorf("OPNsense request failed after %d attempt(s): %w", attempts, err)
}

// NewGuardedClient binds a direct API transport and requires fresh permission
// for every non-GET request. A failed write may already have taken effect.
func NewGuardedClient(options Options, transport *http.Transport, beforeWrite func(context.Context) error) (*Client, error) {
	if transport == nil || beforeWrite == nil || options.AllowInsecure || !strings.HasPrefix(options.Uri, "https://") {
		return nil, errors.New("guarded requests require HTTPS, a transport and a write guard")
	}
	if transport.Proxy != nil || (transport.TLSClientConfig != nil && transport.TLSClientConfig.InsecureSkipVerify) {
		return nil, errors.New("guarded requests require direct, verified TLS")
	}
	c := NewClient(options)
	c.client.HTTPClient.Transport = transport
	c.client.HTTPClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.beforeWrite = beforeWrite
	return c, nil
}

// Requests

func (c *Client) endpointURL(endpoint string) string {
	return fmt.Sprintf("%s/api/%s", strings.TrimRight(c.opts.Uri, "/"), strings.TrimLeft(endpoint, "/"))
}

func (c *Client) getAuth() string {
	auth := c.opts.APIKey + ":" + c.opts.APISecret
	return base64.StdEncoding.EncodeToString([]byte(auth))
}

func (c *Client) doRequest(ctx context.Context, method, endpoint string, body any, resp any) error {

	logger := c.opts.Logger

	// Create IO readers
	var bodyReader io.Reader
	if body != nil {
		// Marshal body into bytes
		bodyBytes, err := json.Marshal(body)
		if err != nil {
			return err
		}

		// Convert body bytes into reader
		bodyReader = bytes.NewReader(bodyBytes)
	}

	// Bound the entire request/retry lifecycle. Without a deadline, a backend
	// reconfigure handler that never returns can block Terraform indefinitely.
	requestCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()

	// Create request
	req, err := retryablehttp.NewRequestWithContext(requestCtx, method, c.endpointURL(endpoint), bodyReader)
	if err != nil {
		return err
	}

	// Add headers
	req.Header.Add("Authorization", fmt.Sprintf("Basic %s", c.getAuth()))
	if body != nil {
		req.Header.Add("Content-Type", "application/json")
	}

	if logger != nil {
		logger.Printf("OPNsense API request: %s %s", method, req.URL.Redacted())
	}

	// Do request
	var res *http.Response
	if c.beforeWrite != nil && method != http.MethodGet {
		if err := c.beforeWrite(requestCtx); err != nil {
			return fmt.Errorf("write blocked: %w", err)
		}
		// Do not replay ambiguous POSTs or follow redirects to a new node.
		// retryablehttp normally opens the request body inside Do.
		req.Body, err = req.GetBody()
		if err != nil {
			return err
		}
		res, err = c.client.HTTPClient.Do(req.Request)
	} else {
		res, err = c.client.Do(req)
	}
	if err != nil {
		return err
	}
	defer res.Body.Close()

	if logger != nil {
		logger.Printf("OPNsense API response: %s %s -> %d", method, req.URL.Redacted(), res.StatusCode)
	}

	// Check for 200
	if res.StatusCode != http.StatusOK {
		return statusError(res.StatusCode)
	}

	// Unmarshal resp JSON data to struct
	err = json.NewDecoder(res.Body).Decode(resp)
	if err != nil {
		return err
	}

	return nil
}

func (c *Client) doEndpointRequest(ctx context.Context, endpoint Endpoint, body, response any) error {
	if err := endpoint.Validate(); err != nil {
		return err
	}
	return c.doRequest(ctx, endpoint.Method, endpoint.Path, body, response)
}

// ReconfigureService defined at the endpoint.
func (c *Client) ReconfigureService(ctx context.Context, endpoint Endpoint) error {
	return c.ReconfigureServiceWithBody(ctx, endpoint, nil)
}

// ReconfigureServiceWithBody reconfigures the service while forwarding optional
// scope metadata returned by the preceding write operation.
func (c *Client) ReconfigureServiceWithBody(ctx context.Context, endpoint Endpoint, body any) error {
	// Handle services without a reconfigure endpoint
	if endpoint.Path == "" {
		return nil
	}

	c.invalidateInventory()
	defer c.invalidateInventory()
	// Send reconfigure request to OPNsense
	respJson := &struct {
		Status string `json:"status,omitempty"`
		Result string `json:"result,omitempty"`
	}{}
	err := c.doEndpointRequest(ctx, endpoint, body, respJson)
	if err != nil {
		return err
	}

	// Since os-wireguard's reconfigure returns {"result":"ok"}, handle both cases
	status := ""
	if respJson.Status != "" {
		status = respJson.Status
	} else if respJson.Result != "" {
		status = respJson.Result
	} else {
		return errors.New("reconfigure returned with unknown status response")
	}

	// Validate service restarted correctly
	status = cases.Lower(language.English).String(
		strings.TrimSpace(status),
	)
	if status != "ok" {
		return fmt.Errorf("reconfigure failed. status: %s", status)
	}

	return nil
}
