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
	"strings"
	"time"
)

// client calls Slack's Web API. Only post writes, and only post uses sendToken.
type client struct {
	base      string
	token     string
	sendToken string
	http      *http.Client
	sleep     func(context.Context, time.Duration) error
}

func newClient(token, sendToken string) *client {
	return &client{
		base:      "https://slack.com/api/",
		token:     token,
		sendToken: sendToken,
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

var errLimited = errors.New("slack's rate limit")

// call makes one request that reads, waiting out rate limits and brief failures.
func (c *client) call(ctx context.Context, method string, params url.Values) (json.RawMessage, error) {
	if !reads.MatchString(method) {
		return nil, fmt.Errorf("%s isn't a method that only reads", method)
	}
	for attempt := 1; ; attempt++ {
		body, wait, err := c.once(ctx, http.MethodGet, method, c.token, params)
		if err == nil || wait == 0 || attempt == attempts || ctx.Err() != nil {
			return body, err
		}
		if err := c.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// post sends a message. It tries again only after a rate limit, when Slack has posted nothing. After any other failure
// the message may be there, and Slack can't be asked to post it only once.
func (c *client) post(ctx context.Context, params url.Values) (json.RawMessage, error) {
	for attempt := 1; ; attempt++ {
		body, wait, err := c.once(ctx, http.MethodPost, "chat.postMessage", c.sendToken, params)
		var refused *apiError
		switch {
		case err == nil:
			return body, nil
		case errors.As(err, &refused) && refused.code != "internal_error" && refused.code != "fatal_error":
			return nil, err
		case !errors.Is(err, errLimited):
			return nil, fmt.Errorf("%w: it may have been sent, so look before you send it again", err)
		case attempt == attempts:
			return nil, err
		}
		if err := c.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// once returns how long to wait before trying again, or zero when trying again won't help.
func (c *client) once(ctx context.Context, verb, method, token string, params url.Values) (json.RawMessage, time.Duration, error) {
	target, form := c.base+method+"?"+params.Encode(), ""
	if verb == http.MethodPost {
		target, form = c.base+method, params.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, verb, target, strings.NewReader(form))
	if err != nil {
		return nil, 0, err
	}
	if verb == http.MethodPost {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	request.Header.Set("Authorization", "Bearer "+token)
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
		return nil, time.Duration(max(seconds, 1)) * time.Second, fmt.Errorf("%s: %w", method, errLimited)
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
