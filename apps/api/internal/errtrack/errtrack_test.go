package errtrack

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/robfig/cron/v3"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type pgError struct{}

func (*pgError) Error() string    { return "duplicate key (repo)=(octo-org/private-repo)" }
func (*pgError) SQLState() string { return "23505" }

// project is a Sentry project that keeps what it was sent.
type project struct {
	mu   sync.Mutex
	sent []string
}

func (p *project) all() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.sent)
}

func client(t *testing.T) (*Client, *project) {
	t.Helper()
	p := &project{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"type":"event"`) {
			p.mu.Lock()
			p.sent = append(p.sent, string(body))
			p.mu.Unlock()
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	c, err := New(Options{DSN: strings.Replace(srv.URL, "http://", "http://public@", 1) + "/1", Environment: "test", Release: "pr-desk@1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	return c, p
}

func contains(t *testing.T, s string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(s, want) {
			t.Errorf("%s\nlacks %s", s, want)
		}
	}
}

func lacks(t *testing.T, s string, privates ...string) {
	t.Helper()
	for _, private := range privates {
		if strings.Contains(s, private) {
			t.Errorf("%s\nholds %s", s, private)
		}
	}
}

// broken is a database whose every statement fails with err.
type broken struct{ err error }

func (b broken) PrepareContext(context.Context, string) (*sql.Stmt, error) { return nil, b.err }
func (b broken) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, b.err
}
func (b broken) QueryContext(context.Context, string, ...any) (*sql.Rows, error) { return nil, b.err }
func (b broken) QueryRowContext(context.Context, string, ...any) *sql.Row        { return nil }

func database(t *testing.T, c *Client, err error) *gorm.DB {
	t.Helper()
	db, openErr := gorm.Open(postgres.New(postgres.Config{Conn: broken{err}}), &gorm.Config{Logger: logger.Discard, SkipDefaultTransaction: true})
	if openErr != nil {
		t.Fatal(openErr)
	}
	if err := c.Queries(db); err != nil {
		t.Fatal(err)
	}
	return db
}

type pull struct {
	ID   uint
	Repo string
}

func find(db *gorm.DB) error {
	return db.Where("repo = ?", "octo-org/private-repo").Find(&[]pull{}).Error
}

// serve answers one request for each path with a router set up like the server's.
func serve(t *testing.T, c *Client, paths ...string) []int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := database(t, c, &pgError{})
	r := gin.New()
	r.Use(gin.CustomRecoveryWithWriter(io.Discard, func(g *gin.Context, _ any) { g.AbortWithStatus(http.StatusInternalServerError) }), c.Requests())
	r.GET("/query/:repo", func(g *gin.Context) {
		if find(db.WithContext(g.Request.Context())) == nil {
			t.Error("the query did not fail")
		}
		g.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to load"})
	})
	r.GET("/plain/:repo", func(g *gin.Context) { g.JSON(http.StatusInternalServerError, gin.H{"error": g.Param("repo")}) })
	r.GET("/panic/:repo", func(g *gin.Context) { explode(errors.New("no such repo " + g.Param("repo"))) })
	r.GET("/github", func(g *gin.Context) { g.Status(http.StatusBadGateway) })
	r.GET("/unconfigured", func(g *gin.Context) { g.Status(http.StatusServiceUnavailable) })
	r.GET("/abort", func(*gin.Context) { panic(http.ErrAbortHandler) })
	r.GET("/gone", func(g *gin.Context) {
		ctx, cancel := context.WithCancel(g.Request.Context())
		cancel()
		g.Request = g.Request.WithContext(ctx)
		_ = find(db.WithContext(ctx))
		g.Status(http.StatusInternalServerError)
	})
	var statuses []int
	for _, path := range paths {
		req := httptest.NewRequest(http.MethodGet, path, strings.NewReader("body-s3cret"))
		req.Header.Set("Authorization", "Bearer ghu_s3cret")
		req.AddCookie(&http.Cookie{Name: "pr_session", Value: "cookie-s3cret"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		statuses = append(statuses, w.Code)
	}
	return statuses
}

//go:noinline
func explode(err error) { panic(err) }

func TestReportsNothingOfTheData(t *testing.T) {
	c, p := client(t)
	if got := serve(t, c, "/query/private-repo?search=s3cret", "/plain/private-repo", "/panic/private-repo"); !slices.Equal(got, []int{500, 500, 500}) {
		t.Fatalf("statuses %v", got)
	}
	c.Close(5 * time.Second)
	sent := p.all()
	if len(sent) != 3 {
		t.Fatalf("%d reports were sent, want one for each request: %q", len(sent), sent)
	}
	slices.SortFunc(sent, func(a, b string) int { return strings.Compare(kindOfReport(a), kindOfReport(b)) })
	contains(t, sent[0], `"type":"database query failed","value":"/query/:repo *errtrack.pgError: SQLSTATE 23505"`)
	contains(t, sent[1], `"type":"request failed","value":"/plain/:repo"`, `"fingerprint":["request failed","/plain/:repo"]`)
	contains(t, sent[2], `"type":"request panicked","value":"/panic/:repo"`, `"function":"explode"`, `"handled":false`)
	for _, report := range sent {
		contains(t, report, `"release":"pr-desk@1.2.3"`, `"environment":"test"`, `"server_name":"pr-desk"`)
		lacks(t, report, "private-repo", "octo-org", "s3cret", "no such repo", "SELECT", "192.0.2.1", "example.com", `"contexts"`, `"modules"`, `"breadcrumbs"`, `"request":`, `"ip_address"`)
	}
}

func kindOfReport(report string) string {
	_, kind, _ := strings.Cut(report, `"exception":[{"type":"`)
	return kind
}

func TestReportsEveryKindOfStatement(t *testing.T) {
	const repo = "octo-org/private-repo"
	for name, run := range map[string]func(*gorm.DB) error{
		"query":  find,
		"create": func(db *gorm.DB) error { return db.Create(&pull{Repo: repo}).Error },
		"update": func(db *gorm.DB) error { return db.Model(&pull{ID: 1}).Update("repo", repo).Error },
		"delete": func(db *gorm.DB) error { return db.Where("repo = ?", repo).Delete(&pull{}).Error },
		"row":    func(db *gorm.DB) error { _, err := db.Model(&pull{}).Where("repo = ?", repo).Rows(); return err },
		"raw":    func(db *gorm.DB) error { return db.Exec("UPDATE pulls SET repo = ?", repo).Error },
	} {
		t.Run(name, func(t *testing.T) {
			c, p := client(t)
			if run(database(t, c, &pgError{})) == nil {
				t.Fatal("the statement did not fail")
			}
			c.Close(5 * time.Second)
			sent := p.all()
			if len(sent) != 1 {
				t.Fatalf("%d reports were sent, want 1", len(sent))
			}
			contains(t, sent[0], `"type":"database query failed"`, "SQLSTATE 23505")
			lacks(t, sent[0], "private-repo", "SELECT", "UPDATE pulls")
		})
	}
}

func TestReportsAPanicInAScheduledJob(t *testing.T) {
	c, p := client(t)
	cron.Recover(c.Jobs(cron.DiscardLogger))(cron.FuncJob(func() { explode(errors.New("octo-org/private-repo")) })).Run()
	c.Close(5 * time.Second)
	sent := strings.Join(p.all(), "\n")
	contains(t, sent, `"type":"scheduled job panicked"`, `"function":"explode"`, `"handled":false`)
	lacks(t, sent, "private-repo")
}

func TestLeavesOut(t *testing.T) {
	c, p := client(t)
	serve(t, c, "/github", "/unconfigured", "/abort", "/gone", "/missing")
	for _, err := range []error{gorm.ErrRecordNotFound, fmt.Errorf("query: %w", context.Canceled)} {
		_ = find(database(t, c, err))
	}
	c.Close(5 * time.Second)
	if sent := p.all(); len(sent) != 0 {
		t.Fatalf("reports were sent: %q", sent)
	}
}

func TestReportsARepeatedFaultNowAndThen(t *testing.T) {
	c, p := client(t)
	now := time.Unix(1_800_000_000, 0)
	c.seen.now = func() time.Time { return now }
	serve(t, c, "/plain/a", "/plain/b", "/query/a")
	now = now.Add(repeatAfter)
	serve(t, c, "/plain/a")
	c.Close(5 * time.Second)
	if n := len(p.all()); n != 3 {
		t.Fatalf("%d reports were sent, want 3", n)
	}
}

// The default of every self-hosted and local installation.
func TestWithoutADSNNothingIsReported(t *testing.T) {
	// The SDK would read the variable itself for an empty DSN.
	t.Setenv("SENTRY_DSN", "https://public@example.com/1")
	c, err := New(Options{})
	if c != nil || err != nil {
		t.Fatalf("New without a DSN: %v, %v; want nil, nil", c, err)
	}
	if c.Jobs(cron.DiscardLogger) != cron.DiscardLogger {
		t.Fatal("the logger was wrapped")
	}
	if got := serve(t, c, "/plain/a", "/panic/a"); !slices.Equal(got, []int{500, 500}) {
		t.Fatalf("statuses %v", got)
	}
	c.Close(time.Second)
}

func TestAMalformedDSNIsNotQuoted(t *testing.T) {
	c, err := New(Options{DSN: "s3cret"})
	if c != nil || err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("New with a malformed DSN: %v, %v", c, err)
	}
}
