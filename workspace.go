package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// conversation is a channel, group or direct message the person is in.
type conversation struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // public, private, group or direct
}

// entry is a message as slk prints it.
type entry struct {
	Channel     string `json:"channel"`
	ChannelName string `json:"channel_name"`
	Kind        string `json:"kind"`
	TS          string `json:"ts"`
	Thread      string `json:"thread,omitempty"` // the ts of the message that started the thread
	Time        string `json:"time"`
	User        string `json:"user"`
	Name        string `json:"name"`
	Bot         bool   `json:"bot,omitempty"`
	Subtype     string `json:"subtype,omitempty"`
	Text        string `json:"text"`
	Edited      string `json:"edited,omitempty"` // when, as a ts
	Replies     int    `json:"replies,omitempty"`
	Link        string `json:"link"`
}

// workspace is what one run has looked up.
type workspace struct {
	*client
	home          string // https://acme.slack.com/
	conversations []conversation
	names         map[string]string
}

func open(ctx context.Context, c *client) (*workspace, error) {
	w := &workspace{client: c, names: map[string]string{}}
	body, err := c.call(ctx, "auth.test", nil)
	if err != nil {
		return nil, err
	}
	var me struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &me); err != nil {
		return nil, err
	}
	w.home = me.URL
	if err := w.loadUsers(ctx); err != nil {
		return nil, err
	}
	return w, w.loadConversations(ctx)
}

func (w *workspace) loadUsers(ctx context.Context) error {
	return w.pages(ctx, "users.list", url.Values{"limit": {"200"}}, func(body json.RawMessage) error {
		var page struct {
			Members []struct {
				ID       string `json:"id"`
				Name     string `json:"name"`
				RealName string `json:"real_name"`
				Profile  struct {
					RealName string `json:"real_name"`
				} `json:"profile"`
			} `json:"members"`
		}
		err := json.Unmarshal(body, &page)
		for _, u := range page.Members {
			w.names[u.ID] = cmp.Or(u.Profile.RealName, u.RealName, u.Name, u.ID)
		}
		return err
	})
}

func (w *workspace) loadConversations(ctx context.Context) error {
	params := url.Values{"limit": {"200"}, "exclude_archived": {"true"}, "types": {"public_channel,private_channel,mpim,im"}}
	return w.pages(ctx, "users.conversations", params, func(body json.RawMessage) error {
		var page struct {
			Channels []struct {
				ID        string `json:"id"`
				Name      string `json:"name"`
				User      string `json:"user"`
				IsIM      bool   `json:"is_im"`
				IsMPIM    bool   `json:"is_mpim"`
				IsPrivate bool   `json:"is_private"`
			} `json:"channels"`
		}
		err := json.Unmarshal(body, &page)
		for _, c := range page.Channels {
			found := conversation{ID: c.ID, Name: c.Name, Kind: "public"}
			switch {
			case c.IsIM:
				found.Kind, found.Name = "direct", w.name(c.User)
			case c.IsMPIM:
				// mpdm-dana--lee-1 is how Slack names a group.
				members := strings.TrimPrefix(c.Name, "mpdm-")
				if i := strings.LastIndex(members, "-"); i > 0 {
					members = members[:i]
				}
				found.Kind, found.Name = "group", strings.ReplaceAll(members, "--", ", ")
			case c.IsPrivate:
				found.Kind = "private"
			}
			w.names[c.ID] = found.Name
			w.conversations = append(w.conversations, found)
		}
		return err
	})
}

// name is what a person or conversation is called, or its ID when Slack didn't say.
func (w *workspace) name(id string) string { return cmp.Or(w.names[id], id) }

var (
	idPattern   = regexp.MustCompile(`^[CDG][A-Z0-9]{6,}$`)
	linkPattern = regexp.MustCompile(`^https://[\w.-]+\.slack\.com/archives/([A-Z0-9]+)(?:/p(\d{10})(\d{6}))?`)
)

// find reads #channel, @person, an ID or a link. A link to a message also names its thread.
func (w *workspace) find(where string) (conversation, string, error) {
	id, thread := where, ""
	if link := linkPattern.FindStringSubmatch(where); link != nil {
		id = link[1]
		if link[2] != "" {
			thread = link[2] + "." + link[3]
		}
		if u, err := url.Parse(where); err == nil && u.Query().Get("thread_ts") != "" {
			thread = u.Query().Get("thread_ts")
		}
	}
	bare := strings.TrimLeft(where, "#@")
	var found []conversation
	for _, c := range w.conversations {
		if c.ID == id {
			return c, thread, nil
		}
		if strings.EqualFold(c.Name, bare) && (where[0] == '@') == (c.Kind == "direct") {
			found = append(found, c)
		}
	}
	switch {
	case len(found) == 1:
		return found[0], "", nil
	case len(found) > 1:
		return conversation{}, "", fmt.Errorf("%s names several conversations: use an ID from slk list", where)
	case idPattern.MatchString(id):
		// Slack may let the person read a public channel they aren't in.
		return conversation{ID: id, Name: id, Kind: "public"}, thread, nil
	}
	return conversation{}, "", fmt.Errorf("you aren't in %s: slk list shows where you are", where)
}

var (
	sendPath = regexp.MustCompile(`^/archives/([A-Z0-9]+)(/p\d{16})?/?$`)
	tsForm   = regexp.MustCompile(`^\d{10}\.\d{6}$`)
)

// checkLink refuses a link to another workspace, and one that find would half understand: a reply would then go to the
// whole channel.
func (w *workspace) checkLink(where string) error {
	if !strings.Contains(where, "://") {
		return nil
	}
	link, err := url.Parse(where)
	if err != nil {
		return err
	}
	if home, err := url.Parse(w.home); err != nil || link.Scheme != "https" || !strings.EqualFold(link.Host, home.Host) {
		return fmt.Errorf("%s isn't a link to %s", where, w.home)
	}
	path := sendPath.FindStringSubmatch(link.EscapedPath()) // as find reads it, so not decoded
	query, err := url.ParseQuery(link.RawQuery)
	threads, channels := query["thread_ts"], query["cid"]
	if path == nil || err != nil || len(threads) > 1 || len(channels) > 1 ||
		len(threads) == 1 && !tsForm.MatchString(threads[0]) || len(channels) == 1 && channels[0] != path[1] {
		return fmt.Errorf("%s isn't a whole link to one channel or message", where)
	}
	return nil
}

func stamp(t time.Time) string { return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000) }

func when(ts string) time.Time {
	seconds, micros, _ := strings.Cut(ts, ".")
	s, _ := strconv.ParseInt(seconds, 10, 64)
	us, _ := strconv.ParseInt(micros, 10, 64)
	return time.Unix(s, us*1000)
}

// nameBot looks up an app's bot, which users.list leaves out. Without an answer, it goes by its ID.
func (w *workspace) nameBot(ctx context.Context, id string) string {
	if _, known := w.names[id]; !known {
		var found struct {
			Bot struct {
				Name string `json:"name"`
			} `json:"bot"`
		}
		if body, err := w.call(ctx, "bots.info", url.Values{"bot": {id}}); err == nil {
			_ = json.Unmarshal(body, &found)
		}
		w.names[id] = cmp.Or(found.Bot.Name, id)
	}
	return w.names[id]
}

func (w *workspace) entry(ctx context.Context, c conversation, m message) entry {
	e := entry{Channel: c.ID, ChannelName: c.Name, Kind: c.Kind, TS: m.TS, Time: when(m.TS).UTC().Format(time.RFC3339Nano),
		User: cmp.Or(m.User, m.BotID), Bot: m.BotID != "", Subtype: m.Subtype, Text: plain(m.markup(), w.name),
		Edited: m.Edited.TS, Replies: m.ReplyCount, Link: m.Permalink}
	e.Name = cmp.Or(w.names[m.User], m.BotProfile.Name, m.Username)
	if e.Name == "" && m.BotID != "" {
		e.Name = w.nameBot(ctx, m.BotID)
	}
	e.Name = cmp.Or(e.Name, e.User)
	if m.ThreadTS != "" && m.ThreadTS != m.TS {
		e.Thread = m.ThreadTS
	}
	if e.Link == "" {
		e.Link = w.home + "archives/" + c.ID + "/p" + strings.Replace(m.TS, ".", "", 1)
		if e.Thread != "" {
			e.Link += "?thread_ts=" + e.Thread + "&cid=" + c.ID
		}
	}
	return e
}

func (w *workspace) messages(ctx context.Context, method string, params url.Values) ([]message, error) {
	var all []message
	err := w.pages(ctx, method, params, func(body json.RawMessage) error {
		var page struct {
			Messages []message `json:"messages"`
		}
		err := json.Unmarshal(body, &page)
		all = append(all, page.Messages...)
		return err
	})
	return all, err
}

func (w *workspace) history(ctx context.Context, c conversation, since time.Time) ([]message, error) {
	return w.messages(ctx, "conversations.history", url.Values{"channel": {c.ID}, "oldest": {stamp(since)}, "limit": {"200"}})
}

// thread is a message and its replies. Slack includes the first message whatever oldest says.
func (w *workspace) thread(ctx context.Context, c conversation, root string, since time.Time) ([]message, error) {
	return w.messages(ctx, "conversations.replies", url.Values{"channel": {c.ID}, "ts": {root}, "oldest": {stamp(since)}, "limit": {"200"}})
}

// root is the message that started the thread a message is in, or the message itself. A link to a reply doesn't always
// say which that is, and Slack wants the root to reply to.
func (w *workspace) root(ctx context.Context, c conversation, ts string) (string, error) {
	body, err := w.call(ctx, "conversations.replies", url.Values{"channel": {c.ID}, "ts": {ts}, "limit": {"1"}})
	if err != nil {
		return "", err
	}
	var page struct {
		Messages []message `json:"messages"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return "", err
	}
	for _, m := range page.Messages {
		if m.TS == ts {
			return cmp.Or(m.ThreadTS, ts), nil
		}
	}
	return "", fmt.Errorf("there's no such message in %s, so nothing was sent", c.Name)
}

// literal escapes text, so that nothing in it becomes a link or notifies anyone.
var literal = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// send posts text that's already literal, as a reply when thread is set.
func (w *workspace) send(ctx context.Context, c conversation, thread, text string) (entry, error) {
	params := url.Values{"channel": {c.ID}, "text": {text}}
	if thread != "" {
		params.Set("thread_ts", thread)
	}
	body, err := w.post(ctx, params)
	if err != nil {
		return entry{}, err
	}
	var sent struct {
		Channel string  `json:"channel"`
		TS      string  `json:"ts"`
		Message message `json:"message"`
	}
	err = json.Unmarshal(body, &sent)
	if err != nil || !tsForm.MatchString(sent.TS) || sent.Channel != c.ID || sent.Message.ThreadTS != thread {
		return entry{}, fmt.Errorf("slack took the message, but didn't confirm it's in %s: look before you send it again", c.Name)
	}
	sent.Message.TS = sent.TS
	return w.entry(ctx, c, sent.Message), nil
}

// changed is everything written or edited in a conversation since a time. It looks for new replies to any thread that
// started since threads.
func (w *workspace) changed(ctx context.Context, c conversation, since, threads time.Time) ([]entry, error) {
	if since.Before(threads) {
		threads = since
	}
	top, err := w.history(ctx, c, threads)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []entry{}
	from := stamp(since)
	keep := func(m message) {
		if !seen[m.TS] && (m.TS >= from || m.Edited.TS >= from) {
			seen[m.TS] = true
			out = append(out, w.entry(ctx, c, m))
		}
	}
	for _, m := range top {
		keep(m)
		if m.ReplyCount == 0 || m.LatestReply < from {
			continue
		}
		replies, err := w.thread(ctx, c, m.TS, since)
		if err != nil {
			return nil, err
		}
		for _, r := range replies {
			keep(r)
		}
	}
	slices.SortFunc(out, func(a, b entry) int { return strings.Compare(a.TS, b.TS) })
	return out, nil
}

// search is Slack's own search, newest first.
func (w *workspace) search(ctx context.Context, words string, limit int) ([]entry, error) {
	out := []entry{}
	for page := 1; len(out) < limit; page++ {
		body, err := w.call(ctx, "search.messages", url.Values{"query": {words}, "sort": {"timestamp"},
			"count": {strconv.Itoa(min(limit, 100))}, "page": {strconv.Itoa(page)}})
		if err != nil {
			return nil, err
		}
		var found struct {
			Messages struct {
				Matches []struct {
					message
					Channel struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"channel"`
				} `json:"matches"`
				Paging struct {
					Pages int `json:"pages"`
				} `json:"paging"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &found); err != nil {
			return nil, err
		}
		for _, m := range found.Messages.Matches {
			c := conversation{ID: m.Channel.ID, Name: m.Channel.Name, Kind: "public"}
			if i := slices.IndexFunc(w.conversations, func(known conversation) bool { return known.ID == c.ID }); i >= 0 {
				c = w.conversations[i]
			}
			if u, err := url.Parse(m.Permalink); err == nil && m.ThreadTS == "" {
				m.ThreadTS = u.Query().Get("thread_ts")
			}
			out = append(out, w.entry(ctx, c, m.message))
		}
		if page >= found.Messages.Paging.Pages {
			break
		}
	}
	return out[:min(len(out), limit)], nil
}
