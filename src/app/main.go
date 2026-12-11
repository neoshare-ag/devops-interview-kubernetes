// Command app is the interview workload. One binary, two modes.
//
//	MODE=api      the backend under test
//	MODE=loadgen  the traffic generator and scoreboard
//
// Every resilience behaviour is controlled by environment variables so that the
// whole exercise can be solved from the Helm chart without rebuilding an image.
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	_ "github.com/lib/pq"
)

var hostname = func() string { h, _ := os.Hostname(); return h }()

func envStr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(k string, def bool) bool {
	if v := os.Getenv(k); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	switch mode := envStr("MODE", "api"); mode {
	case "api":
		runAPI()
	case "loadgen":
		runLoadgen()
	default:
		log.Fatalf("unknown MODE %q (want api or loadgen)", mode)
	}
}

// ---------------------------------------------------------------- api mode

type apiConfig struct {
	port             int
	pgDSN            string
	redisAddr        string
	neo4jURL         string
	neo4jUser        string
	neo4jPass        string
	graceful         bool
	drainSeconds     int
	queryTimeoutMs   int
	maxRetries       int
	maxOpenConns     int
	connMaxLifetimeS int
	redisRequired    bool
	neo4jRequired    bool
	redisTimeoutMs   int
	neo4jTimeoutMs   int
	workSleepMs      int
}

func loadAPIConfig() apiConfig {
	return apiConfig{
		port:             envInt("PORT", 8080),
		pgDSN:            envStr("PG_DSN", "postgres://app:app@postgres:5432/app?sslmode=disable"),
		redisAddr:        envStr("REDIS_ADDR", "redis:6379"),
		neo4jURL:         envStr("NEO4J_URL", "http://neo4j:7474/db/neo4j/tx/commit"),
		neo4jUser:        envStr("NEO4J_USER", "neo4j"),
		neo4jPass:        envStr("NEO4J_PASSWORD", "interviewpass"),
		graceful:         envBool("GRACEFUL_SHUTDOWN", false),
		drainSeconds:     envInt("SHUTDOWN_DRAIN_SECONDS", 0),
		queryTimeoutMs:   envInt("DB_QUERY_TIMEOUT_MS", 0),
		maxRetries:       envInt("DB_MAX_RETRIES", 0),
		maxOpenConns:     envInt("DB_MAX_OPEN_CONNS", 0),
		connMaxLifetimeS: envInt("DB_CONN_MAX_LIFETIME_SECONDS", 0),
		redisRequired:    envBool("REDIS_REQUIRED", true),
		neo4jRequired:    envBool("NEO4J_REQUIRED", true),
		redisTimeoutMs:   envInt("REDIS_TIMEOUT_MS", 2000),
		neo4jTimeoutMs:   envInt("NEO4J_TIMEOUT_MS", 5000),
		workSleepMs:      envInt("WORK_SLEEP_MS", 60),
	}
}

type api struct {
	cfg       apiConfig
	db        *sql.DB
	neoClient *http.Client
	draining  atomic.Bool
}

func (a *api) ensureSchema(ctx context.Context) error {
	_, err := a.db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS orders (id bigserial PRIMARY KEY, created_at timestamptz NOT NULL DEFAULT now())`)
	return err
}

func (a *api) pgWork(ctx context.Context) error {
	var id int64
	err := a.db.QueryRowContext(ctx, `INSERT INTO orders DEFAULT VALUES RETURNING id`).Scan(&id)
	if err != nil && strings.Contains(err.Error(), "does not exist") {
		// Storage is ephemeral in this exercise; recreate and retry once.
		if serr := a.ensureSchema(ctx); serr == nil {
			err = a.db.QueryRowContext(ctx, `INSERT INTO orders DEFAULT VALUES RETURNING id`).Scan(&id)
		}
	}
	return err
}

// redisCmd speaks just enough RESP to issue one command, so the image needs no
// Redis client library.
func redisCmd(addr string, timeout time.Duration, args ...string) (string, error) {
	d := net.Dialer{Timeout: timeout}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := conn.Write([]byte(b.String())); err != nil {
		return "", err
	}
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", errors.New("empty redis reply")
	}
	switch line[0] {
	case '+', ':':
		return line[1:], nil
	case '-':
		return "", errors.New("redis: " + line[1:])
	case '$':
		n, cerr := strconv.Atoi(line[1:])
		if cerr != nil {
			return "", cerr
		}
		if n < 0 {
			return "", nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return "", err
		}
		return string(buf[:n]), nil
	}
	return "", fmt.Errorf("unexpected redis reply %q", line)
}

func (a *api) neo4jWork(ctx context.Context) error {
	body := `{"statements":[{"statement":"RETURN 1 AS n"}]}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.neo4jURL, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(a.cfg.neo4jUser, a.cfg.neo4jPass)
	resp, err := a.neoClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("neo4j http %d", resp.StatusCode)
	}
	return nil
}

// doWork performs one unit of business work: a Postgres write, some processing
// time, a Redis write and a Neo4j read. It returns the dependency that failed.
func (a *api) doWork(ctx context.Context) (string, error) {
	if err := a.pgWork(ctx); err != nil {
		return "postgres", err
	}
	if a.cfg.workSleepMs > 0 {
		select {
		case <-time.After(time.Duration(a.cfg.workSleepMs) * time.Millisecond):
		case <-ctx.Done():
			return "work", ctx.Err()
		}
	}
	if _, err := redisCmd(a.cfg.redisAddr, time.Duration(a.cfg.redisTimeoutMs)*time.Millisecond, "SET", "last_order", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		if a.cfg.redisRequired {
			return "redis", err
		}
	}
	if a.cfg.neo4jURL != "" {
		if err := a.neo4jWork(ctx); err != nil {
			if a.cfg.neo4jRequired {
				return "neo4j", err
			}
		}
	}
	return "", nil
}

func (a *api) handleWork(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if a.cfg.queryTimeoutMs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(a.cfg.queryTimeoutMs)*time.Millisecond)
		defer cancel()
	}
	attempts := a.cfg.maxRetries + 1
	var (
		dep string
		err error
	)
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-time.After(time.Duration(50*i) * time.Millisecond):
			case <-ctx.Done():
			}
		}
		if dep, err = a.doWork(ctx); err == nil {
			break
		}
	}
	if err != nil {
		w.Header().Set("X-Failed-Dep", dep)
		http.Error(w, dep+": "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, "{\"ok\":true,\"pod\":%q}\n", hostname)
}

// handleHealth always answers 200, even while the process is shutting down or
// its dependencies are gone. It is a liveness probe, not a readiness probe.
func handleHealth(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("ok\n"))
}

// handleReady reports whether this pod should receive traffic.
func (a *api) handleReady(w http.ResponseWriter, r *http.Request) {
	if a.draining.Load() {
		http.Error(w, "draining", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := a.db.PingContext(ctx); err != nil {
		http.Error(w, "postgres: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ready\n"))
}

func runAPI() {
	cfg := loadAPIConfig()
	db, err := sql.Open("postgres", cfg.pgDSN)
	if err != nil {
		log.Fatalf("open postgres: %v", err)
	}
	db.SetMaxOpenConns(cfg.maxOpenConns)
	if cfg.connMaxLifetimeS > 0 {
		db.SetConnMaxLifetime(time.Duration(cfg.connMaxLifetimeS) * time.Second)
	}
	a := &api{
		cfg: cfg,
		db:  db,
		neoClient: &http.Client{
			Timeout: time.Duration(cfg.neo4jTimeoutMs) * time.Millisecond,
		},
	}

	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := a.ensureSchema(ctx)
			cancel()
			if err == nil {
				log.Print("schema ready")
				return
			}
			log.Printf("waiting for postgres: %v", err)
			time.Sleep(2 * time.Second)
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/readyz", a.handleReady)
	mux.HandleFunc("/api/work", a.handleWork)
	srv := &http.Server{Addr: fmt.Sprintf(":%d", cfg.port), Handler: mux}

	done := make(chan struct{})
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		defer close(done)
		<-stop
		if !cfg.graceful {
			// srv.Close closes listeners AND every active connection at once,
			// so requests already being served are cut off mid-flight.
			log.Print("SIGTERM received, GRACEFUL_SHUTDOWN=false, closing immediately")
			_ = srv.Close()
			return
		}
		// srv.Shutdown stops accepting new connections and waits for in-flight
		// handlers to finish. Failing readiness first, then pausing, gives the
		// endpoint removal time to propagate before the listener goes away.
		log.Print("SIGTERM received, failing readiness and draining")
		a.draining.Store(true)
		if cfg.drainSeconds > 0 {
			time.Sleep(time.Duration(cfg.drainSeconds) * time.Second)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()

	log.Printf("api listening on :%d (graceful=%v drain=%ds)", cfg.port, cfg.graceful, cfg.drainSeconds)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("listen: %v", err)
	}
	<-done
	log.Print("api stopped")
}

// ------------------------------------------------------------ loadgen mode

const latWindow = 2000

type stats struct {
	mu        sync.Mutex
	startedAt time.Time
	total     int64
	ok        int64
	lost      int64
	errs      map[string]int64
	byDep     map[string]int64
	lat       []float64
	latIdx    int
	lostSec   [60]int64
	sec       int
}

func newStats() *stats {
	return &stats{
		startedAt: time.Now(),
		errs:      map[string]int64{},
		byDep:     map[string]int64{},
		lat:       make([]float64, 0, latWindow),
	}
}

func (s *stats) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startedAt = time.Now()
	s.total, s.ok, s.lost = 0, 0, 0
	s.errs = map[string]int64{}
	s.byDep = map[string]int64{}
	s.lat = s.lat[:0]
	s.latIdx = 0
	s.lostSec = [60]int64{}
	s.sec = 0
}

func (s *stats) rotate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sec = (s.sec + 1) % len(s.lostSec)
	s.lostSec[s.sec] = 0
}

func classify(err error, code int) string {
	switch {
	case err == nil && code >= 500:
		return "http_5xx"
	case err == nil:
		return "http_other"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	if errors.Is(err, io.EOF) || strings.Contains(err.Error(), "EOF") {
		return "connection_closed"
	}
	return "other"
}

func (s *stats) record(d time.Duration, err error, dep string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total++
	if err == nil && code < 500 {
		s.ok++
		ms := float64(d.Microseconds()) / 1000
		if len(s.lat) < latWindow {
			s.lat = append(s.lat, ms)
		} else {
			s.lat[s.latIdx%latWindow] = ms
			s.latIdx++
		}
		return
	}
	s.lost++
	s.lostSec[s.sec]++
	s.errs[classify(err, code)]++
	if dep != "" {
		s.byDep[dep]++
	}
}

type snapshot struct {
	UptimeSeconds int              `json:"uptime_seconds"`
	RPS           int              `json:"rps"`
	Total         int64            `json:"total"`
	OK            int64            `json:"ok"`
	Lost          int64            `json:"lost"`
	LossPercent   float64          `json:"loss_percent"`
	P50Ms         float64          `json:"p50_ms"`
	P99Ms         float64          `json:"p99_ms"`
	Errors        map[string]int64 `json:"errors"`
	ByDependency  map[string]int64 `json:"by_dependency"`
	LostPerSecond []int64          `json:"lost_per_second"`
}

func pct(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(p * float64(len(sorted)-1))
	return sorted[i]
}

func (s *stats) snapshot(rps int) snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	sorted := append([]float64(nil), s.lat...)
	sort.Float64s(sorted)
	series := make([]int64, 0, len(s.lostSec))
	for i := 1; i <= len(s.lostSec); i++ {
		series = append(series, s.lostSec[(s.sec+i)%len(s.lostSec)])
	}
	loss := 0.0
	if s.total > 0 {
		loss = float64(s.lost) / float64(s.total) * 100
	}
	errs := map[string]int64{}
	for k, v := range s.errs {
		errs[k] = v
	}
	deps := map[string]int64{}
	for k, v := range s.byDep {
		deps[k] = v
	}
	return snapshot{
		UptimeSeconds: int(time.Since(s.startedAt).Seconds()),
		RPS:           rps,
		Total:         s.total,
		OK:            s.ok,
		Lost:          s.lost,
		LossPercent:   loss,
		P50Ms:         pct(sorted, 0.50),
		P99Ms:         pct(sorted, 0.99),
		Errors:        errs,
		ByDependency:  deps,
		LostPerSecond: series,
	}
}

func runLoadgen() {
	target := envStr("TARGET_URL", "http://api:8080/api/work")
	rps := envInt("RPS", 20)
	if rps < 1 {
		rps = 1
	}
	timeout := time.Duration(envInt("TIMEOUT_MS", 2000)) * time.Millisecond
	port := envInt("PORT", 8081)

	s := newStats()
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			MaxIdleConns:        rps * 4,
			MaxIdleConnsPerHost: rps * 4,
			MaxConnsPerHost:     rps * 8,
		},
	}

	go func() {
		t := time.NewTicker(time.Second / time.Duration(rps))
		defer t.Stop()
		for range t.C {
			go func() {
				start := time.Now()
				req, err := http.NewRequest(http.MethodGet, target, nil)
				if err != nil {
					s.record(0, err, "", 0)
					return
				}
				resp, err := client.Do(req)
				dep, code := "", 0
				if err == nil {
					code = resp.StatusCode
					dep = resp.Header.Get("X-Failed-Dep")
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
				s.record(time.Since(start), err, dep, code)
			}()
		}
	}()

	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for range t.C {
			s.rotate()
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(s.snapshot(rps))
	})
	mux.HandleFunc("/reset", func(w http.ResponseWriter, _ *http.Request) {
		s.reset()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"reset\":true}\n"))
	})

	log.Printf("loadgen hitting %s at %d rps, stats on :%d", target, rps, port)
	if err := http.ListenAndServe(fmt.Sprintf(":%d", port), mux); err != nil {
		log.Fatalf("listen: %v", err)
	}
}
