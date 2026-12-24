// Package errtrack reports faults of the server to a Sentry project its operator chooses with SENTRY_DSN: failed database queries, answers with status 500 and panics, in requests and in scheduled jobs. Without the variable, which is how PR Desk is built and shipped, nothing is reported to anyone, and neither the source nor the image names a project.
//
// A report says what the code says and nothing of anyone's data: a constant message, the route's template (never the path), the Go types of the error with PostgreSQL's SQLSTATE, and the functions, files and lines of the stack. It never holds an error's text, a panic's value, SQL, an account, a repository, a pull request, a token, or anything of the request or of an answer from GitHub. The web application and the prdesk command line client contain no Sentry code.
package errtrack

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/gin-gonic/gin"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

const (
	// repeatAfter is how long a fault stays quiet after it was reported, so one that every request hits is reported now and then rather than each time.
	repeatAfter = 5 * time.Minute
	// maxSeen bounds the kinds of faults remembered for that; at the bound they are forgotten.
	maxSeen = 256
	// maxTypes bounds the Go types named in one report.
	maxTypes = 8
)

// Options is what a Client reports as.
type Options struct {
	// DSN is the Sentry project's DSN (SENTRY_DSN). Empty reports nothing.
	DSN string
	// Environment (SENTRY_ENVIRONMENT) and Release are the event's.
	Environment string
	Release     string
}

// Client reports faults in the background. A nil Client reports nothing.
type Client struct {
	sentry *sentry.Client
	seen   *seen
}

// seen is when each kind of fault was last reported.
type seen struct {
	mu   sync.Mutex
	last map[string]time.Time
	now  func() time.Time
}

// New is a client of the project at o.DSN, or nil, which reports nothing, when it is empty.
func New(o Options) (*Client, error) {
	if o.DSN == "" {
		return nil, nil
	}
	c, err := sentry.NewClient(sentry.ClientOptions{
		Dsn:         o.DSN,
		Environment: o.Environment,
		Release:     o.Release,
		// The SDK would otherwise send the host's name.
		ServerName: "pr-desk",
		// Every fault is reported; no trace, profile, log or breadcrumb is.
		SampleRate:       1,
		EnableTracing:    false,
		TracesSampleRate: 0,
		MaxBreadcrumbs:   -1,
		DataCollection:   nothing(),
		// The default integrations add the machine, the module list and the SENTRY_TAGS_* environment.
		Integrations: func([]sentry.Integration) []sentry.Integration { return nil },
		BeforeSend:   scrub,
	})
	if err != nil {
		// The SDK's error quotes the DSN.
		return nil, errors.New("SENTRY_DSN is not a valid DSN")
	}
	return &Client{sentry: c, seen: &seen{last: map[string]time.Time{}, now: time.Now}}, nil
}

// Close waits for the reports being sent, for at most wait.
func (c *Client) Close(wait time.Duration) {
	if c != nil {
		c.sentry.Flush(wait)
	}
}

type requestKey struct{}

// request is what the reports of one request share.
type request struct {
	route string
	// reported is set once a failed query of the request was reported: the 500 it leads to says nothing more.
	reported atomic.Bool
}

// Requests reports panics and answers with status 500. It goes inside the recovery middleware, which still answers the panic. 502 is GitHub's failure, and 503 says that something is not configured or that the database is away, which its failed queries report.
func (c *Client) Requests() gin.HandlerFunc {
	return func(g *gin.Context) {
		if c == nil {
			g.Next()
			return
		}
		state := &request{route: g.FullPath()}
		if state.route == "" {
			state.route = "unmatched"
		}
		g.Request = g.Request.WithContext(context.WithValue(g.Request.Context(), requestKey{}, state))
		defer func() {
			if v := recover(); v != nil {
				// Panics that only say the client went away.
				if err, _ := v.(error); !errors.Is(err, http.ErrAbortHandler) && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
					c.report(fault{message: "request panicked", route: state.route, err: err, panicked: true})
				}
				panic(v)
			}
		}()
		g.Next()
		if g.Writer.Status() == http.StatusInternalServerError && !state.reported.Load() && g.Request.Context().Err() == nil {
			c.report(fault{message: "request failed", route: state.route})
		}
	}
}

// Queries has db report the queries that fail. It adds callbacks and leaves db's logger alone, because that logger prints the first caller outside of gorm, which a wrapper around it would become.
func (c *Client) Queries(db *gorm.DB) error {
	if c == nil {
		return nil
	}
	on := db.Callback()
	for _, statements := range []interface {
		Register(string, func(*gorm.DB)) error
	}{on.Create(), on.Query(), on.Update(), on.Delete(), on.Row(), on.Raw()} {
		if err := statements.Register("errtrack:report", c.queried); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) queried(db *gorm.DB) {
	ctx, err := db.Statement.Context, db.Error
	// A row that is not there is an answer, and a canceled query has nobody waiting for it.
	if err == nil || errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	f := fault{message: "database query failed", err: err}
	if state, ok := ctx.Value(requestKey{}).(*request); ok {
		f.route = state.route
		state.reported.Store(true)
	}
	c.report(f)
}

// Jobs is next, also reporting the panics cron.Recover hands it.
func (c *Client) Jobs(next cron.Logger) cron.Logger {
	if c == nil {
		return next
	}
	return &jobs{Logger: next, client: c}
}

type jobs struct {
	cron.Logger
	client *Client
}

func (j *jobs) Error(err error, msg string, keysAndValues ...interface{}) {
	j.client.report(fault{message: "scheduled job panicked", err: err, panicked: true})
	j.Logger.Error(err, msg, keysAndValues...)
}

type fault struct {
	// message is a constant of the code, route the request's template or "" outside of one.
	message, route string
	err            error
	panicked       bool
}

func (c *Client) report(f fault) {
	trace, at := stack()
	kind := kindOf(f.err)
	if !c.seen.first(strings.Join([]string{f.message, f.route, kind, at}, "|")) {
		return
	}
	handled := !f.panicked
	event := sentry.NewEvent()
	event.Level = sentry.LevelError
	event.Transaction = f.route
	if f.route != "" {
		event.Tags = map[string]string{"route": f.route}
	}
	event.Exception = []sentry.Exception{{
		Type:       f.message,
		Value:      strings.TrimSpace(f.route + " " + kind),
		Mechanism:  &sentry.Mechanism{Type: "generic", Handled: &handled},
		Stacktrace: trace,
	}}
	// A 500 without an error is seen from the middleware only, so by their stacks they would all be one issue.
	if f.err == nil && !f.panicked {
		event.Fingerprint = []string{f.message, f.route}
	}
	c.sentry.CaptureEvent(event, nil, nil)
}

// first reports whether kind was not reported within repeatAfter, and notes that it is now.
func (s *seen) first(kind string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if at, ok := s.last[kind]; ok && now.Sub(at) < repeatAfter {
		return false
	}
	if len(s.last) >= maxSeen {
		clear(s.last)
	}
	s.last[kind] = now
	return true
}

// kindOf is the Go types err wraps or joins, outermost first, with the SQLSTATE of a PostgreSQL error and the words of one of the Go runtime's own errors, which hold only types and numbers; "" for none. It is never another error's text.
func kindOf(err error) string {
	var kinds []string
	var walk func(error)
	walk = func(e error) {
		if e == nil || len(kinds) == maxTypes {
			return
		}
		switch kind := fmt.Sprintf("%T", e); kind {
		// These only carry text or other errors.
		case "*fmt.wrapError", "*fmt.wrapErrors", "*errors.errorString", "*errors.joinError":
		default:
			kinds = append(kinds, kind)
		}
		switch w := e.(type) {
		case interface{ Unwrap() error }:
			walk(w.Unwrap())
		case interface{ Unwrap() []error }:
			for _, joined := range w.Unwrap() {
				walk(joined)
			}
		}
	}
	walk(err)
	var sql interface{ SQLState() string }
	if errors.As(err, &sql) {
		kinds = append(kinds, "SQLSTATE "+sql.SQLState())
	}
	var failure runtime.Error
	if errors.As(err, &failure) {
		kinds = append(kinds, failure.Error())
	}
	return strings.Join(kinds, ": ")
}

// stack is the calling goroutine's stack without this package's own frames, and the function of this program nearest to the fault: a panic's frames are still on the stack while it is recovered.
func stack() (*sentry.Stacktrace, string) {
	s := sentry.NewStacktrace()
	if s == nil {
		return nil, ""
	}
	at := ""
	kept := s.Frames[:0]
	for _, f := range s.Frames {
		if strings.HasSuffix(f.Module, "/internal/errtrack") && !strings.HasSuffix(f.AbsPath+f.Filename, "_test.go") {
			continue
		}
		// The whole server is package main.
		if f.InApp = f.Module == "main"; f.InApp {
			at = f.Function
		}
		kept = append(kept, f)
	}
	s.Frames = kept
	return s, at
}

// nothing has the SDK collect no personal data by itself: no user, and no headers, cookies, query or bodies.
func nothing() *sentry.DataCollection {
	off := &sentry.KeyValueCollectionBehavior{Mode: sentry.CollectionOff}
	return &sentry.DataCollection{
		UserInfo:    sentry.Set(false),
		Cookies:     off,
		HTTPHeaders: &sentry.HeaderCollectionConfig{Request: off, Response: off},
		HTTPBodies:  []sentry.BodyType{},
		QueryParams: off,
	}
}

// scrub is the last look at an event before it is sent. report puts none of this in one; should a later change or a new version of the SDK, it still does not leave the server.
func scrub(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	event.User = sentry.User{}
	event.Request = nil
	event.Breadcrumbs = nil
	event.Contexts = nil
	event.Modules = nil
	event.Attachments = nil
	event.Message = ""
	for i := range event.Exception {
		if trace := event.Exception[i].Stacktrace; trace != nil {
			for j := range trace.Frames {
				f := &trace.Frames[j]
				f.Vars, f.PreContext, f.ContextLine, f.PostContext = nil, nil, "", nil
			}
		}
	}
	return event
}
