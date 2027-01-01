package mailreplies

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type counts struct{ judged, replied, blocked, left, failed int }

// Command runs once over the mailbox. It logs counts only: never an address, a subject or a text.
func Command(args []string, log io.Writer) int {
	flags := flag.NewFlagSet("answer", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	mail := flags.String("mail-url", "", "the mail server")
	reader := flags.String("agent-url", "", "the closed agent's own address in kagent")
	server := flags.String("mail-hostname", "", "the name the mail server signs its checks with")
	name := flags.String("name", "", "whom the agent writes for")
	signIn := flags.String("sign-in", "", "a folder with the files username and password")
	send := flags.Bool("send", false, "send replies and mark mail; without it nothing is written")
	if flags.Parse(args) != nil || flags.NArg() > 0 || !validURL(*mail) || !validURL(*reader) || *server == "" || *name == "" {
		_, _ = fmt.Fprintln(log, "mail replies: invalid configuration")
		return 2
	}
	user, userErr := os.ReadFile(*signIn + "/username")
	password, passwordErr := os.ReadFile(*signIn + "/password")
	if userErr != nil || passwordErr != nil || len(user) == 0 || len(password) == 0 {
		_, _ = fmt.Fprintln(log, "mail replies: the sign-in could not be read")
		return 2
	}
	// Neither service redirects, and a redirect would carry mail elsewhere.
	client := &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Minute)
	defer cancel()
	box := &mailbox{url: strings.TrimSuffix(*mail, "/"), user: strings.TrimSpace(string(user)), password: strings.TrimSpace(string(password)), http: client}
	done, err := run(ctx, box, agent{url: *reader, http: client, poll: 5 * time.Second, limit: 5 * time.Minute}, *name, *server, *send, time.Now())
	_, _ = fmt.Fprintf(log, "mail replies: send=%t judged=%d replied=%d to-block=%d left=%d failed=%d\n",
		*send, done.judged, done.replied, done.blocked, done.left, done.failed)
	if err != nil {
		_, _ = fmt.Fprintln(log, "mail replies: stopped:", err)
	}
	if err != nil || done.failed > 0 {
		return 1
	}
	return 0
}

func validURL(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" && parsed.User == nil
}

func run(ctx context.Context, box *mailbox, reader agent, name, server string, send bool, now time.Time) (counts, error) {
	var done counts
	if err := box.open(ctx); err != nil {
		return done, err
	}
	for m, err := range box.waiting(ctx, now) {
		if err != nil {
			return done, err
		}
		if done.judged == maxJudged || done.replied == maxReplies {
			break
		}
		from := sender(m)
		// Genuine newsletters and notices need neither an answer nor a verdict.
		if box.own[strings.ToLower(from)] || automated(m) && authenticated(m, server) {
			continue
		}
		last, _, err := box.last(ctx, m)
		if err != nil {
			return done, err
		}
		if !last {
			continue
		}
		mayReply := answerable(m, box.own, server)
		if mayReply {
			lately, err := box.answeredLately(ctx, from, now)
			if err != nil {
				return done, err
			}
			mayReply = !lately
		}
		done.judged++
		v, err := reader.judge(ctx, name, m, mayReply)
		if errors.Is(err, errTools) {
			return done, err
		}
		if err != nil {
			done.failed++ // Not marked, so the next run tries again.
			continue
		}
		body := ""
		if v.Verdict == "reply" && mayReply {
			body = compose(v, name)
		}
		switch {
		case v.Verdict == "block":
			done.blocked++
			if send {
				err = box.mark(ctx, m.ID, markBlock, folderBlock)
			}
		case body == "":
			done.left++
			if send {
				err = box.mark(ctx, m.ID, markLeft, "")
			}
		default:
			if !send {
				done.replied++
				continue
			}
			err = answer(ctx, box, m, name, body)
			if errors.Is(err, errChanged) {
				// The maintainer may have just answered. The next run looks again.
				continue
			}
			if err == nil {
				done.replied++
			}
		}
		if err != nil {
			return done, err
		}
	}
	return done, nil
}

func answer(ctx context.Context, box *mailbox, m message, name, body string) error {
	// The folder first: making it changes the mailbox, and the draft below refuses a changed one.
	if _, err := box.folder(ctx, folderAnswered); err != nil {
		return err
	}
	last, state, err := box.last(ctx, m)
	if err != nil {
		return err
	}
	if !last {
		return errChanged
	}
	// The draft comes before the mark. Wherever this stops, either nothing was written and the next run tries
	// again, or a draft is there that the maintainer sees and that holds every later run back.
	draft, err := box.draft(ctx, m, name, body, state)
	if err != nil {
		return err
	}
	if err := box.mark(ctx, m.ID, markAnswered, folderAnswered); err != nil {
		return err
	}
	return box.submit(ctx, m, draft)
}
