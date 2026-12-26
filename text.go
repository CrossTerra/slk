package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
)

// message is a message as Slack's history, thread and search methods return it.
type message struct {
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts"`
	Subtype     string `json:"subtype"`
	User        string `json:"user"`
	BotID       string `json:"bot_id"`
	Username    string `json:"username"`
	Text        string `json:"text"`
	ReplyCount  int    `json:"reply_count"`
	LatestReply string `json:"latest_reply"`
	Permalink   string `json:"permalink"`
	Edited      struct {
		TS string `json:"ts"`
	} `json:"edited"`
	BotProfile struct {
		Name string `json:"name"`
	} `json:"bot_profile"`
	Attachments []attachment      `json:"attachments"`
	Blocks      []json.RawMessage `json:"blocks"`
	Files       []struct {
		Name string `json:"name"`
	} `json:"files"`
}

type attachment struct {
	Fallback  string `json:"fallback"`
	Pretext   string `json:"pretext"`
	Title     string `json:"title"`
	TitleLink string `json:"title_link"`
	Text      string `json:"text"`
	Fields    []struct {
		Title string `json:"title"`
		Value string `json:"value"`
	} `json:"fields"`
	Blocks []json.RawMessage `json:"blocks"`
	// FromURL is set on a preview Slack made of a link in the message.
	FromURL string `json:"from_url"`
}

// markup is everything a message says, in Slack's own markup. Apps often leave the text empty and use attachments or
// blocks. Blocks are read only when the text is empty, since the text otherwise repeats them. A link's preview is left
// out: the message doesn't say it.
func (m *message) markup() string {
	var out lines
	out.add(m.Text)
	if m.Text == "" {
		out.addBlocks(m.Blocks)
	}
	for _, a := range m.Attachments {
		if a.FromURL != "" {
			continue
		}
		before := len(out.all)
		out.add(a.Pretext)
		if a.Title != "" && a.TitleLink != "" {
			out.add("<" + a.TitleLink + "|" + a.Title + ">")
		} else {
			out.add(a.Title)
		}
		out.add(a.Text)
		for _, f := range a.Fields {
			out.add(strings.Trim(f.Title+": "+f.Value, ": "))
		}
		out.addBlocks(a.Blocks)
		if len(out.all) == before {
			out.add(a.Fallback)
		}
	}
	for _, f := range m.Files {
		if f.Name != "" {
			out.add("[file: " + f.Name + "]")
		}
	}
	return strings.Join(out.all, "\n")
}

// lines collects text, leaving out what was already said.
type lines struct{ all []string }

func (l *lines) add(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	for _, said := range l.all {
		if said == text {
			return
		}
	}
	l.all = append(l.all, text)
}

func (l *lines) addBlocks(blocks []json.RawMessage) {
	for _, raw := range blocks {
		var block any
		if json.Unmarshal(raw, &block) == nil {
			l.add(blockText(block))
		}
	}
}

// blockText is the words in a block of any kind. Slack nests a dozen kinds, which keep their words in the same few
// places.
func blockText(node any) string {
	switch v := node.(type) {
	case []any:
		var parts []string
		for _, item := range v {
			if text := blockText(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, " ")
	case map[string]any:
		str := func(name string) string { s, _ := v[name].(string); return s }
		switch str("type") {
		case "actions", "input":
			return "" // buttons and menus
		case "link":
			if text := str("text"); text != "" {
				return "<" + str("url") + "|" + text + ">"
			}
			return "<" + str("url") + ">"
		case "user":
			return "<@" + str("user_id") + ">"
		case "channel":
			return "<#" + str("channel_id") + ">"
		}
		if text := str("text"); text != "" {
			return strings.TrimSpace(text)
		}
		var parts []string
		for _, name := range []string{"title", "text", "fields", "elements", "alt_text"} {
			text := str(name)
			if text == "" {
				text = blockText(v[name])
			}
			if text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

var (
	angled = regexp.MustCompile(`<([^<>\n]+)>`)
	escape = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")
)

// plain turns Slack's markup into text a person can read, with names for IDs.
func plain(markup string, name func(id string) string) string {
	return escape.Replace(angled.ReplaceAllStringFunc(markup, func(found string) string {
		target, label, _ := strings.Cut(found[1:len(found)-1], "|")
		if target == "" {
			return label
		}
		switch target[0] {
		case '@':
			return "@" + name(target[1:])
		case '#':
			return "#" + name(target[1:])
		case '!':
			if label != "" {
				return "@" + strings.TrimPrefix(label, "@")
			}
			word, _, _ := strings.Cut(target[1:], "^")
			return "@" + word
		}
		if label == "" || label == target {
			return target
		}
		return label + " (" + target + ")"
	}))
}

// clean removes control characters, so a message can't move the cursor or rewrite the screen.
func clean(text string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return -1
		}
		return r
	}, text)
}
