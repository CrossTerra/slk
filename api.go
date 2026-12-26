package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// client calls Slack's Web API. It only reads.
type client struct {
	base  string
	token string
	http  *http.Client
	sleep func(context.Context, time.Duration) error
}

func newClient(token string) *client {
	return &client{
		base:  "https://slack.com/api/",
		token: token,
		http: &http.Client{
			Timeout: time.Minute,
			// The token must not follow a redirect to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("slack redirected the request") },
		},
		sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
	}
}

// reads matches the API methods that only read, by how Slack names them.
var reads = regexp.MustCompile(`^([a-zA-Z]+\.)+(list|info|history|replies|members|get|test|messages|files|all|conversations|lookupByEmail|getPermalink|getPresence)$`)

// apiError is Slack's own refusal.
type apiError struct{ method, code, needed string }

func (e *apiError) Error() string {
	if e.needed != "" {
		return fmt.Sprintf("%s: the token needs the %s scope", e.method, e.needed)
	}
	return fmt.Sprintf("%s: %s", e.method, e.code)
}

const attempts = 8

// call makes one request, waiting out rate limits and brief failures.
func (c *client) call(ctx context.Context, method string, params url.Values) (json.RawMessage, error) {
	if !reads.MatchString(method) {
		return nil, fmt.Errorf("%s isn't a method that only reads", method)
	}
	for attempt := 1; ; attempt++ {
		body, wait, err := c.once(ctx, method, params)
		if err == nil || wait == 0 || attempt == attempts || ctx.Err() != nil {
			return body, err
		}
		if err := c.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// once returns how long to wait before trying again, or zero when trying again won't help.
func (c *client) once(ctx context.Context, method string, params url.Values) (json.RawMessage, time.Duration, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+method+"?"+params.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	response, err := c.http.Do(request)
	if err != nil {
		// The error names the URL, whose query can hold search words.
		var failure *url.Error
		if errors.As(err, &failure) {
			err = failure.Err
		}
		return nil, 2 * time.Second, fmt.Errorf("%s: %w", method, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	switch {
	case response.StatusCode == http.StatusTooManyRequests:
		seconds, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return nil, time.Duration(max(seconds, 1)) * time.Second, fmt.Errorf("%s: slack's rate limit", method)
	case response.StatusCode != http.StatusOK:
		wait := time.Duration(0)
		if response.StatusCode >= 500 {
			wait = 2 * time.Second
		}
		return nil, wait, fmt.Errorf("%s: slack answered %s", method, response.Status)
	case err != nil:
		return nil, 2 * time.Second, fmt.Errorf("%s: %w", method, err)
	}
	var envelope struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		Needed string `json:"needed"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, 0, fmt.Errorf("%s: slack's answer isn't JSON", method)
	}
	if !envelope.OK {
		return nil, 0, &apiError{method, envelope.Error, envelope.Needed}
	}
	return body, 0, nil
}

// pages calls a method until Slack has no more pages.
func (c *client) pages(ctx context.Context, method string, params url.Values, each func(json.RawMessage) error) error {
	query := url.Values{}
	for name, values := range params {
		query[name] = values
	}
	for {
		body, err := c.call(ctx, method, query)
		if err != nil {
			return err
		}
		if err := each(body); err != nil {
			return err
		}
		var page struct {
			Metadata struct {
				Next string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := json.Unmarshal(body, &page); err != nil || page.Metadata.Next == "" {
			return err
		}
		if page.Metadata.Next == query.Get("cursor") {
			return fmt.Errorf("%s: slack repeated a page", method)
		}
		query.Set("cursor", page.Metadata.Next)
	}
}
