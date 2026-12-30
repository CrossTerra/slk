// Slk reads Slack from the command line, and sends messages. It keeps nothing on disk.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const usage = `slk reads Slack, and sends messages. It can't edit or delete anything.

  slk list                          the conversations you're in
  slk read WHERE [--since 2d]       a conversation, or a thread
  slk search WORDS [--limit 20]     Slack's own search, such as 'from:@dana deploy'
  slk export [--since 2d]           what's new or edited everywhere you are, as JSON lines
  slk send WHERE [TEXT]             post a message as you, from standard input without TEXT
  slk api METHOD [name=value]...    any read-only API method, such as conversations.info channel=C012

WHERE is #channel, @person, an ID, or a link to a channel, message or thread.
Sending to a link to a message replies in its thread. An @name in TEXT notifies nobody.
Flags for send go before WHERE, so TEXT can start with a dash.
--since takes an age (12h, 2d, 1w) or a date (2026-12-01).
--json prints one JSON object per line.
export also finds new replies to threads up to two weeks old. --threads 30d looks back further.

SLACK_TOKEN holds a user token (xoxp-) with these scopes:
  channels:history groups:history im:history mpim:history
  channels:read groups:read im:read mpim:read users:read search:read
Only send uses SLACK_SEND_TOKEN, a user token with chat:write from an app of its own.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, newClient(os.Getenv("SLACK_TOKEN"), os.Getenv("SLACK_SEND_TOKEN")), os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "slk:", clean(err.Error()))
		os.Exit(1)
	}
}

type options struct {
	json           bool
	limit          int
	since, threads time.Time
}

func run(ctx context.Context, c *client, args []string, in io.Reader, out, problems io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, usage)
		return nil
	}
	command := args[0]
	args, o, err := parse(args[1:], command == "send")
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(out, usage)
		return nil
	}
	if err != nil {
		return err
	}
	do, takes := map[string]func(*workspace) error{
		"list":   func(w *workspace) error { return list(w, o, out) },
		"read":   func(w *workspace) error { return read(ctx, w, args[0], o, out) },
		"search": func(w *workspace) error { return search(ctx, w, strings.Join(args, " "), o, out) },
		"export": func(w *workspace) error { return export(ctx, w, o, out, problems) },
		"send":   func(w *workspace) error { return send(ctx, w, args, in, o, out) },
	}[command], map[string]int{"read": 1, "search": 1, "send": 1, "api": 1}[command]
	switch {
	case do == nil && command != "api":
		return fmt.Errorf("there's no command %q: run slk --help", command)
	case len(args) < takes, takes == 0 && len(args) > 0, command == "read" && len(args) > 1, command == "send" && len(args) > 2:
		return fmt.Errorf("that's not how %s works: run slk --help", command)
	case takes == 1 && args[0] == "":
		return fmt.Errorf("%s needs something to look for", command)
	case c.token == "":
		return errors.New("set SLACK_TOKEN to a Slack user token: slk --help lists the scopes it needs")
	case command == "send" && c.sendToken == "":
		return errors.New("set SLACK_SEND_TOKEN to a Slack user token with the chat:write scope")
	case command == "send" && !strings.HasPrefix(strings.TrimPrefix(c.sendToken, "xoxe."), "xoxp-"):
		return errors.New("SLACK_SEND_TOKEN isn't a user token (xoxp-), which send needs to post as you")
	case command == "api":
		return api(ctx, c, args[0], args[1:], out)
	}
	w, err := open(ctx, c)
	if err != nil {
		return err
	}
	return do(w)
}

// parse takes flags from anywhere, or only from the front when the rest is to be taken as it is.
func parse(args []string, literal bool) (rest []string, o options, err error) {
	flags := flag.NewFlagSet("slk", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.BoolVar(&o.json, "json", false, "")
	flags.IntVar(&o.limit, "limit", 20, "")
	since, threads := flags.String("since", "2d", ""), flags.String("threads", "2w", "")
	for {
		if err := flags.Parse(args); err != nil {
			return nil, o, err
		}
		if args = flags.Args(); len(args) == 0 || literal {
			rest = append(rest, args...)
			break
		}
		rest, args = append(rest, args[0]), args[1:]
	}
	if o.limit < 1 {
		return nil, o, errors.New("--limit must be at least 1")
	}
	if o.since, err = parseAge(*since); err != nil {
		return nil, o, err
	}
	o.threads, err = parseAge(*threads)
	return rest, o, err
}

var agePattern = regexp.MustCompile(`^([0-9]{1,4})([hdw])$`)

func parseAge(text string) (time.Time, error) {
	if age := agePattern.FindStringSubmatch(text); age != nil {
		n, _ := strconv.Atoi(age[1])
		return time.Now().Add(-time.Duration(n) * map[string]time.Duration{"h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[age[2]]), nil
	}
	date, err := time.ParseInLocation(time.DateOnly, text, time.Local)
	if err != nil {
		return date, fmt.Errorf("%q isn't an age like 12h, 2d or 1w, or a date like 2026-12-01", text)
	}
	return date, nil
}

func printJSON(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func list(w *workspace, o options, out io.Writer) error {
	for _, c := range w.conversations {
		if o.json {
			if err := printJSON(out, c); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(out, "%-12s %-8s %s\n", c.ID, c.Kind, clean(c.Name)); err != nil {
			return err
		}
	}
	return nil
}

func read(ctx context.Context, w *workspace, where string, o options, out io.Writer) error {
	c, root, err := w.find(where)
	if err != nil {
		return err
	}
	var found []message
	if root != "" {
		found, err = w.thread(ctx, c, root, time.Unix(0, 0))
	} else {
		found, err = w.history(ctx, c, o.since)
		for i, j := 0, len(found)-1; i < j; i, j = i+1, j-1 {
			found[i], found[j] = found[j], found[i] // oldest first, like a thread
		}
	}
	if err != nil {
		return err
	}
	entries := make([]entry, len(found))
	for i, m := range found {
		entries[i] = w.entry(ctx, c, m)
	}
	return show(entries, o, false, out)
}

func search(ctx context.Context, w *workspace, words string, o options, out io.Writer) error {
	entries, err := w.search(ctx, words, o.limit)
	if err != nil {
		return err
	}
	return show(entries, o, true, out)
}

const longest = 4000 // Slack may split anything longer into several messages

func send(ctx context.Context, w *workspace, args []string, in io.Reader, o options, out io.Writer) error {
	if err := w.checkLink(args[0]); err != nil {
		return err
	}
	c, thread, err := w.find(args[0])
	if err != nil {
		return err
	}
	var text string
	if len(args) == 2 {
		text = args[1]
	} else if text, err = readText(ctx, in); err != nil {
		return err
	}
	text = literal.Replace(strings.TrimRight(text, "\r\n"))
	switch {
	case strings.TrimSpace(text) == "":
		return errors.New("there's nothing to send")
	case utf8.RuneCountInString(text) > longest:
		return fmt.Errorf("the message is longer than %d characters, counting &, < and > as Slack does", longest)
	}
	if thread != "" {
		if thread, err = w.root(ctx, c, thread); err != nil {
			return err
		}
	}
	sent, err := w.send(ctx, c, thread, text)
	if err != nil {
		return err
	}
	if err := show([]entry{sent}, o, true, out); err != nil {
		return fmt.Errorf("the message was sent, but: %w", err)
	}
	return nil
}

// readText refuses more than could be sent, and stops waiting when ctx ends.
func readText(ctx context.Context, in io.Reader) (string, error) {
	type result struct {
		text []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		const most = 2 * longest * utf8.UTFMax // with room for line breaks at the end, which send drops
		text, err := io.ReadAll(io.LimitReader(in, most+1))
		if err == nil && len(text) > most {
			err = fmt.Errorf("the message is longer than %d characters", longest)
		}
		done <- result{text, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-done:
		return string(r.text), r.err
	}
}

func show(entries []entry, o options, everywhere bool, out io.Writer) error {
	for _, e := range entries {
		if o.json {
			if err := printJSON(out, e); err != nil {
				return err
			}
			continue
		}
		where := ""
		if everywhere {
			where = "  " + e.ChannelName
		}
		replies := ""
		if e.Replies > 0 {
			replies = fmt.Sprintf("  (%d replies)", e.Replies)
		}
		text := strings.ReplaceAll(clean(e.Text), "\n", "\n  ")
		_, err := fmt.Fprintf(out, "%s  %s%s%s\n  %s\n  %s\n\n", when(e.TS).Format("2006-01-02 15:04"), clean(e.Name), clean(where), replies, text, clean(e.Link))
		if err != nil {
			return err
		}
	}
	return nil
}

// export goes on past a conversation it can't read, and then fails, so a caller has what there is and knows it isn't
// everything.
func export(ctx context.Context, w *workspace, o options, out, problems io.Writer) error {
	failed := 0
	for _, c := range w.conversations {
		entries, err := w.changed(ctx, c, o.since, o.threads)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var refused *apiError
		if errors.As(err, &refused) && refused.code == "channel_not_found" {
			// Slack goes on listing some old direct messages that it no longer has.
			fmt.Fprintf(problems, "slk: skipped %s: slack lists it, but says it doesn't exist\n", c.ID)
			continue
		}
		if err != nil {
			failed++
			fmt.Fprintf(problems, "slk: %s: %v\n", c.ID, err)
			continue
		}
		for _, e := range entries {
			if err := printJSON(out, e); err != nil {
				return err
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d conversations couldn't be read", failed, len(w.conversations))
	}
	return nil
}

func api(ctx context.Context, c *client, method string, args []string, out io.Writer) error {
	params := url.Values{}
	for _, arg := range args {
		name, value, ok := strings.Cut(arg, "=")
		if !ok {
			return fmt.Errorf("%q isn't name=value", arg)
		}
		params.Add(name, value)
	}
	body, err := c.call(ctx, method, params)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n", body)
	return err
}
