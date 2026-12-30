package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// slack is a fake Slack. Its answers are keyed by method, then by method and channel, thread or cursor.
type slack struct {
	*testing.T
	client  *client
	answers map[string]string
	calls   []string
	posted  []url.Values
	input   string
	waited  []time.Duration
	handle  func(w http.ResponseWriter, r *http.Request) bool // true when it answered
}

func newSlack(t *testing.T) *slack {
	s := &slack{T: t, answers: map[string]string{
		"auth.test":     `{"ok":true,"url":"https://acme.slack.com/"}`,
		"users.list":    `{"ok":true,"members":[{"id":"U0DANA","name":"dana","profile":{"real_name":"Dana Scully"}}],"response_metadata":{"next_cursor":"u2"}}`,
		"users.list u2": `{"ok":true,"members":[{"id":"U0LEE","name":"lee"}],"response_metadata":{"next_cursor":""}}`,
		"users.conversations": `{"ok":true,"channels":[{"id":"C0ENG000","name":"eng"},{"id":"C0SECRET","name":"secret","is_private":true},
			{"id":"D0DANA00","is_im":true,"user":"U0DANA"},{"id":"G0GROUP0","name":"mpdm-dana--lee-1","is_mpim":true,"is_private":true}]}`,
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, q := strings.TrimPrefix(r.URL.Path, "/"), r.URL.Query()
		verb, token := http.MethodGet, "xoxp-test"
		if method == "chat.postMessage" {
			verb, token = http.MethodPost, "xoxp-send"
			if err := r.ParseForm(); err != nil || len(q) != 0 {
				t.Errorf("posted %v, %v", r.URL, err)
			}
			s.posted = append(s.posted, r.PostForm)
		}
		if r.Method != verb || r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("%s %s with %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		s.calls = append(s.calls, method+" "+q.Get("channel")+q.Get("ts"))
		if s.handle != nil && s.handle(w, r) {
			return
		}
		for _, key := range []string{method + " " + q.Get("channel") + q.Get("ts") + q.Get("cursor"), method} {
			if answer, ok := s.answers[key]; ok {
				io.WriteString(w, answer)
				return
			}
		}
		io.WriteString(w, `{"ok":true,"messages":[]}`)
	}))
	t.Cleanup(server.Close)
	s.client = newClient("xoxp-test", "xoxp-send")
	s.client.base = server.URL + "/"
	s.client.sleep = func(_ context.Context, d time.Duration) error { s.waited = append(s.waited, d); return nil }
	return s
}

func (s *slack) run(args ...string) (out, problems string, err error) {
	var stdout, stderr bytes.Buffer
	err = run(context.Background(), s.client, args, strings.NewReader(s.input), &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

func (s *slack) must(args ...string) string {
	s.Helper()
	out, problems, err := s.run(args...)
	if err != nil {
		s.Fatalf("slk %q: %v\n%s", args, err, problems)
	}
	return out
}

func entries(t *testing.T, out string) (all []entry) {
	t.Helper()
	for decoder := json.NewDecoder(strings.NewReader(out)); decoder.More(); {
		var e entry
		if err := decoder.Decode(&e); err != nil {
			t.Fatal(err)
		}
		all = append(all, e)
	}
	return all
}

func ago(d time.Duration) string { return stamp(time.Now().Add(-d)) }

const hour = time.Hour

func TestList(t *testing.T) {
	want := "C0ENG000     public   eng\nC0SECRET     private  secret\nD0DANA00     direct   Dana Scully\nG0GROUP0     group    dana, lee\n"
	if got := newSlack(t).must("list"); got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
}

func TestExportFindsWhatIsNewAnywhere(t *testing.T) {
	s := newSlack(t)
	fresh, edit, old, quiet, reply := ago(hour), ago(2*hour), ago(100*hour), ago(120*hour), ago(3*hour)
	s.answers["conversations.history C0ENG000"] = fmt.Sprintf(`{"ok":true,"messages":[
		{"ts":%q,"user":"U0DANA","text":"new, for <@U0LEE>"},
		{"ts":%q,"user":"U0LEE","text":"old thread","thread_ts":%[2]q,"reply_count":2,"latest_reply":%[3]q},
		{"ts":%[4]q,"user":"U0LEE","text":"old and edited","edited":{"ts":%[5]q}}],"response_metadata":{"next_cursor":"p2"}}`, fresh, old, reply, ago(90*hour), edit)
	s.answers["conversations.history C0ENG000p2"] = fmt.Sprintf(`{"ok":true,"messages":[
		{"ts":%q,"user":"U0LEE","text":"quiet thread","thread_ts":%[1]q,"reply_count":1,"latest_reply":%[2]q}]}`, quiet, ago(119*hour))
	s.answers["conversations.replies C0ENG000"+old] = fmt.Sprintf(`{"ok":true,"messages":[
		{"ts":%q,"user":"U0LEE","text":"old thread","thread_ts":%[1]q},{"ts":%[2]q,"user":"U0DANA","text":"late reply","thread_ts":%[1]q}]}`, old, reply)

	out, problems, err := s.run("export", "--since", "1d")
	got := entries(t, out)
	if err != nil || problems != "" || len(got) != 3 {
		t.Fatalf("%v %s\n%s", err, problems, out)
	}
	if got[0].Text != "old and edited" || got[0].Edited != edit || got[1].Text != "late reply" || got[1].Thread != old {
		t.Fatalf("got %+v", got)
	}
	last := got[2]
	if last.Text != "new, for @lee" || last.Name != "Dana Scully" || last.ChannelName != "eng" || last.Kind != "public" ||
		last.Link != "https://acme.slack.com/archives/C0ENG000/p"+strings.Replace(fresh, ".", "", 1) {
		t.Fatalf("got %+v", last)
	}
	if !strings.HasSuffix(got[1].Link, "?thread_ts="+old+"&cid=C0ENG000") {
		t.Fatalf("a reply's link must open its thread: %s", got[1].Link)
	}
	if calls := strings.Join(s.calls, "\n"); strings.Contains(calls, "replies C0ENG000"+quiet) {
		t.Fatal("read a thread with nothing new")
	}
}

func TestExportGoesOnPastAFailureAndSaysSo(t *testing.T) {
	s := newSlack(t)
	s.answers["conversations.history C0ENG000"] = `{"ok":false,"error":"internal_error"}`
	s.answers["conversations.history D0DANA00"] = fmt.Sprintf(`{"ok":true,"messages":[{"ts":%q,"user":"U0DANA","text":"hi"}]}`, ago(hour))
	out, problems, err := s.run("export")
	if len(entries(t, out)) != 1 || !strings.Contains(problems, "C0ENG000: conversations.history: internal_error") ||
		err == nil || err.Error() != "1 of 4 conversations couldn't be read" {
		t.Fatalf("%v\n%s\n%s", err, problems, out)
	}
}

func TestExportSkipsAConversationSlackNoLongerHas(t *testing.T) {
	s := newSlack(t)
	s.answers["conversations.history D0DANA00"] = `{"ok":false,"error":"channel_not_found"}`
	if _, problems, err := s.run("export"); err != nil || !strings.Contains(problems, "skipped D0DANA00") {
		t.Fatalf("%v\n%s", err, problems)
	}
}

func TestBotsHaveNames(t *testing.T) {
	s := newSlack(t)
	s.answers["bots.info"] = `{"ok":true,"bot":{"id":"B1","name":"Alerts"}}`
	s.answers["conversations.history C0ENG000"] = fmt.Sprintf(`{"ok":true,"messages":[{"ts":%q,"bot_id":"B1","text":"a"},{"ts":%q,"bot_id":"B1","text":"b"},
		{"ts":%q,"bot_id":"B2","text":"c","bot_profile":{"name":"Deploys"}}]}`, ago(hour), ago(2*hour), ago(3*hour))
	var names []string
	for _, e := range entries(t, s.must("export")) {
		names = append(names, e.Name)
	}
	if fmt.Sprint(names) != "[Deploys Alerts Alerts]" || strings.Count(strings.Join(s.calls, "\n"), "bots.info") != 1 {
		t.Fatalf("%v from %v", names, s.calls)
	}
	s.answers["bots.info"] = `{"ok":false,"error":"bot_not_found"}`
	if out := s.must("export"); !strings.Contains(out, `"name":"B1"`) {
		t.Fatal(out)
	}
}

func TestRead(t *testing.T) {
	s := newSlack(t)
	s.answers["conversations.history D0DANA00"] = `{"ok":true,"messages":[{"ts":"1794132600.000200","user":"U0DANA","text":"second"},{"ts":"1794132000.000100","user":"U0DANA","text":"first"}]}`
	s.answers["conversations.replies C0ENG0001794120000.000500"] = `{"ok":true,"messages":[{"ts":"1794120000.000500","user":"U0LEE","text":"root"},{"ts":"1794120001.000500","user":"U0DANA","text":"reply"}]}`
	for _, where := range []string{"@dana scully", "D0DANA00", "https://acme.slack.com/archives/D0DANA00"} {
		out := s.must("read", where)
		if strings.Index(out, "first") > strings.Index(out, "second") || !strings.Contains(out, "Dana Scully") {
			t.Fatalf("%s:\n%s", where, out)
		}
	}
	for _, link := range []string{"https://acme.slack.com/archives/C0ENG000/p1794120000000500",
		"https://acme.slack.com/archives/C0ENG000/p1794120001000500?thread_ts=1794120000.000500&cid=C0ENG000"} {
		if out := s.must("read", link, "--json"); len(entries(t, out)) != 2 {
			t.Fatalf("%s:\n%s", link, out)
		}
	}
	for _, where := range []string{"#dana scully", "#nowhere", "nowhere"} {
		if _, _, err := s.run("read", where); err == nil || !strings.Contains(err.Error(), "you aren't in") {
			t.Fatalf("%s: %v", where, err)
		}
	}
}

func TestSearch(t *testing.T) {
	s := newSlack(t)
	s.answers["search.messages"] = `{"ok":true,"messages":{"paging":{"pages":1},"matches":[{"ts":"1794130000.000600","user":"U0LEE","text":"deploy",
		"channel":{"id":"C0SECRET","name":"secret"},"permalink":"https://acme.slack.com/archives/C0SECRET/p1794130000000600?thread_ts=1794120000.000500"}]}}`
	got := entries(t, s.must("search", "from:@lee", "deploy", "--json"))
	if len(got) != 1 || got[0].Kind != "private" || got[0].Thread != "1794120000.000500" {
		t.Fatalf("got %+v", got)
	}
}

func TestSlackIsOnlyRead(t *testing.T) {
	s := newSlack(t)
	for _, method := range []string{"chat.postMessage", "chat.delete", "conversations.mark", "conversations.join", "reactions.add", "files.upload",
		"users.profile.set", "conversations.history/../chat.postMessage", "https://evil.test/a.list", "list", "admin.users.remove", ""} {
		if _, _, err := s.run("api", method); err == nil {
			t.Errorf("called %q", method)
		}
	}
	if len(s.calls) != 0 {
		t.Fatalf("called %v", s.calls)
	}
	if out := s.must("api", "users.list", "cursor=u2"); !strings.Contains(out, "U0LEE") {
		t.Fatal(out)
	}
}

func TestSend(t *testing.T) {
	s := newSlack(t)
	s.answers["chat.postMessage"] = `{"ok":true,"channel":"D0DANA00","ts":"1794132600.000200","message":{"user":"U0LEE","bot_id":"B1","text":"a &lt;!channel&gt; &amp; b"}}`
	out := s.must("send", "@dana scully", "a <!channel> & b\n")
	if !strings.Contains(out, "lee  Dana Scully\n  a <!channel> & b\n  https://acme.slack.com/archives/D0DANA00/p1794132600000200\n") {
		t.Fatal(out)
	}
	s.answers["chat.postMessage"] = strings.Replace(s.answers["chat.postMessage"], "D0DANA00", "C0ENG000", 1)
	s.input = "  from a file\nin two lines\n"
	s.must("send", "#eng")
	s.must("send", "#eng", "--json") // text, not a flag, and not a reason to read the input
	s.answers["chat.postMessage"] = strings.Replace(s.answers["chat.postMessage"], `"message":{`, `"message":{"thread_ts":"1794120000.000500",`, 1)
	s.answers["conversations.replies"] = `{"ok":true,"messages":[{"ts":"1794120000.000500"}]}`
	got := entries(t, s.must("send", "--json", "https://ACME.slack.com/archives/C0ENG000/p1794120000000500", "-1 from me"))
	if len(got) != 1 || got[0].Thread != "1794120000.000500" {
		t.Fatalf("got %+v", got)
	}
	// A link to a reply that doesn't name its thread, and text that's only too long until its last line break is dropped.
	s.answers["conversations.replies"] = `{"ok":true,"messages":[{"ts":"1794120009.000500","thread_ts":"1794120000.000500"}]}`
	s.input = strings.Repeat("🚲", longest) + "\n"
	s.must("send", "https://acme.slack.com/archives/C0ENG000/p1794120009000500")
	want := []url.Values{
		{"channel": {"D0DANA00"}, "text": {"a &lt;!channel&gt; &amp; b"}},
		{"channel": {"C0ENG000"}, "text": {"  from a file\nin two lines"}},
		{"channel": {"C0ENG000"}, "text": {"--json"}},
		{"channel": {"C0ENG000"}, "text": {"-1 from me"}, "thread_ts": {"1794120000.000500"}},
		{"channel": {"C0ENG000"}, "text": {strings.Repeat("🚲", longest)}, "thread_ts": {"1794120000.000500"}},
	}
	if !reflect.DeepEqual(s.posted, want) {
		t.Fatalf("posted %v", s.posted)
	}
}

func TestNothingIsSentByMistake(t *testing.T) {
	s := newSlack(t)
	for _, args := range [][]string{{"send"}, {"send", ""}, {"send", "#eng"}, {"send", "#eng", " \n"}, {"send", "#eng", "two", "words"},
		{"send", "#nowhere", "hi"}, {"send", "#eng", strings.Repeat("é", longest+1)}, {"send", "#eng", strings.Repeat("&", longest/5+1)},
		{"send", "https://acme.slack.com/archives/C0ENG000/p1794120000000500", "to a message that isn't there"},
		{"send", "https://other.slack.com/archives/C0ENG000/p1794120000000500", "hi"},
		{"send", "https://acme.slack.com/archives/C0ENG000/p179412000000050", "hi"},
		{"send", "https://acme.slack.com/archives/C0ENG000/p1794120000000500x", "hi"},
		{"send", "https://acme.slack.com/archives/C0ENG000/%701794120000000500", "hi"},
		{"send", "https://acme.slack.com/archives/C0ENG000%5A?cid=C0ENG000Z", "hi"},
		{"send", "https://acme.slack.com/archives/C0ENG000/p1794120000000500?thread_ts=1794120000", "hi"},
		{"send", "https://acme.slack.com/archives/C0ENG000/p1794120000000500?thread_ts=%zz", "hi"},
		{"send", "https://acme.slack.com/archives/C0ENG000/p1794120000000500?thread_ts=1794120000.000500&thread_ts=1794120001.000500", "hi"},
		{"send", "https://acme.slack.com/archives/C0ENG000/p1794120000000500?thread_ts=1794120000.000500&cid=C0SECRET", "hi"}} {
		if _, _, err := s.run(args...); err == nil {
			t.Errorf("slk %.40q succeeded", args)
		}
	}
	for _, token := range []string{"", "xoxb-bot", "xoxe.xoxb-bot"} {
		s.client.sendToken = token
		if _, _, err := s.run("send", "#eng", "hi"); err == nil || !strings.Contains(err.Error(), "SLACK_SEND_TOKEN") {
			t.Errorf("%q: %v", token, err)
		}
	}
	s.client.sendToken = "xoxp-send"
	s.input = "start" + strings.Repeat("\n", 5*longest) + "end"
	if _, _, err := s.run("send", "#eng"); err == nil || !strings.Contains(err.Error(), "longer") {
		t.Errorf("sent part of the input: %v", err)
	}
	if len(s.posted) != 0 {
		t.Fatalf("posted %v", s.posted)
	}
}

func TestNothingIsSentTwice(t *testing.T) {
	for said, c := range map[string]struct {
		status int
		body   string
		unsure bool
	}{
		"a refusal":       {200, `{"ok":false,"error":"channel_not_found"}`, false},
		"slack's failure": {200, `{"ok":false,"error":"internal_error"}`, true},
		"a gateway":       {502, "", true},
		"not JSON":        {200, "<html>", true},
		"a redirect":      {307, "", true},
	} {
		s := newSlack(t)
		s.handle = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost {
				return false
			}
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
			return true
		}
		_, _, err := s.run("send", "#eng", "hi")
		if err == nil || strings.Contains(err.Error(), "may have been sent") != c.unsure || len(s.posted) != 1 {
			t.Errorf("%s: posted %d times, %v", said, len(s.posted), err)
		}
	}

	s := newSlack(t)
	s.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if len(s.posted) != 1 {
			return false
		}
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	s.answers["chat.postMessage"] = `{"ok":true,"channel":"C0ENG000","ts":"1794132600.000200","message":{"user":"U0LEE","text":"hi"}}`
	s.must("send", "#eng", "hi")
	if len(s.posted) != 2 || fmt.Sprint(s.waited) != "[7s]" {
		t.Fatalf("posted %d times, waited %v", len(s.posted), s.waited)
	}
}

func TestAnUnclearReceiptIsNotSuccess(t *testing.T) {
	for _, answer := range []string{`{"ok":true}`, `{"ok":true,"channel":"C0SECRET","ts":"1794132600.000200"}`,
		`{"ok":true,"channel":"C0ENG000","ts":"soon"}`, `{"ok":true,"channel":"C0ENG000","ts":"1794132600.000200","message":{"thread_ts":"1794120000.000500"}}`} {
		s := newSlack(t)
		s.answers["chat.postMessage"] = answer
		if out, _, err := s.run("send", "#eng", "hi"); err == nil || out != "" || !strings.Contains(err.Error(), "slack took the message") {
			t.Errorf("%s: %q, %v", answer, out, err)
		}
	}
}

func TestSendStopsWaitingForInput(t *testing.T) {
	s := newSlack(t)
	in, writer := io.Pipe()
	defer writer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := run(ctx, s.client, []string{"send", "#eng"}, in, io.Discard, io.Discard); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestWaitsOutLimitsAndFailures(t *testing.T) {
	s := newSlack(t)
	n := 0
	s.handle = func(w http.ResponseWriter, _ *http.Request) bool {
		n++
		switch n {
		case 1:
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			return false
		}
		return true
	}
	s.must("api", "auth.test")
	if fmt.Sprint(s.waited) != "[7s 2s]" {
		t.Fatalf("waited %v", s.waited)
	}
	s.handle = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	if _, _, err := s.run("api", "auth.test"); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("got %v", err)
	}
}

func TestTheTokenStaysWithSlack(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed a redirect") }))
	defer other.Close()
	s := newSlack(t)
	s.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/search.messages") {
			return false
		}
		http.Redirect(w, r, other.URL, http.StatusFound)
		return true
	}
	_, _, err := s.run("search", "private words")
	if err == nil || strings.Contains(err.Error(), "xoxp") || strings.Contains(err.Error(), "private") {
		t.Fatalf("got %v", err)
	}
}

func TestAFailedRequestKeepsTheSearchPrivate(t *testing.T) {
	s := newSlack(t)
	s.handle = func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/search.messages") {
			panic(http.ErrAbortHandler) // drops the connection
		}
		return false
	}
	if _, _, err := s.run("search", "private words"); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("got %v", err)
	}
}

func TestErrorsSayWhatToDo(t *testing.T) {
	s := newSlack(t)
	s.answers["users.conversations"] = `{"ok":false,"error":"missing_scope","needed":"im:read"}`
	if _, _, err := s.run("list"); err == nil || err.Error() != "users.conversations: the token needs the im:read scope" {
		t.Fatalf("got %v", err)
	}
	s.client.token = ""
	if _, _, err := s.run("list"); err == nil || !strings.Contains(err.Error(), "SLACK_TOKEN") {
		t.Fatalf("got %v", err)
	}
	for _, args := range [][]string{{"post"}, {"read"}, {"read", "a", "b"}, {"read", ""}, {"list", "x"}, {"export", "--since", "soon"}, {"search"}} {
		if _, _, err := s.run(args...); err == nil {
			t.Errorf("slk %q succeeded", args)
		}
	}
	if out := s.must("read", "--help"); out != usage {
		t.Error("--help didn't help")
	}
}

func TestText(t *testing.T) {
	name := func(id string) string { return map[string]string{"U1": "Dana", "C1": "eng"}[id] }
	for said, c := range map[string]struct{ message, want string }{
		"markup": {`{"text":"<@U1> <#C1|old> <!here> <!subteam^S1|@oncall> <https://x.test|docs> <https://y.test> a &lt;b&gt; &amp;amp;"}`,
			"@Dana #eng @here @oncall docs (https://x.test) https://y.test a <b> &amp;"},
		"odd markup": {`{"text":"<|x> <> <@> <"}`, "x <> @ <"},
		"an app's attachment": {`{"attachments":[{"fallback":"no","pretext":"Merged","title":"#7","title_link":"https://x.test/7","text":"Details","fields":[{"title":"Env","value":"prod"}]}]}`,
			"Merged\n#7 (https://x.test/7)\nDetails\nEnv: prod"},
		"only a fallback":  {`{"attachments":[{"fallback":"Build failed"}]}`, "Build failed"},
		"a link's preview": {`{"text":"see","attachments":[{"from_url":"https://x.test","text":"A page"}]}`, "see"},
		"blocks repeat it": {`{"text":"Done","blocks":[{"type":"section","text":{"type":"mrkdwn","text":"*Done*"}}]}`, "Done"},
		"only blocks": {`{"blocks":[{"type":"header","text":{"type":"plain_text","text":"Deploy"}},{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Undo"}}]},
			{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"by "},{"type":"user","user_id":"U1"}]}]}]}`, "Deploy\nby @Dana"},
		"a file":  {`{"files":[{"name":"plan.pdf"}]}`, "[file: plan.pdf]"},
		"nothing": {`{"blocks":[7,{"type":"new","text":9}]}`, ""},
	} {
		var m message
		if err := json.Unmarshal([]byte(c.message), &m); err != nil {
			t.Fatalf("%s: %v", said, err)
		}
		if got := plain(m.markup(), name); got != c.want {
			t.Errorf("%s: got %q, want %q", said, got, c.want)
		}
	}
}

func TestMessagesCantControlTheTerminal(t *testing.T) {
	s := newSlack(t)
	s.answers["conversations.history C0ENG000"] = `{"ok":true,"messages":[{"ts":"1794132600.000200","username":"x\u001b]0;y\u0007","bot_id":"B1","text":"a\u001b[2J\u202e\r"}]}`
	if out := s.must("read", "#eng"); strings.ContainsAny(out, "\x1b\x07\r\u202e") {
		t.Fatalf("printed %q", out)
	}
}

func TestNothingIsKeptOnDisk(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(home)
	newSlack(t).must("export")
	if files, err := os.ReadDir(home); err != nil || len(files) != 0 {
		t.Fatalf("left %v, %v", files, err)
	}
}
