package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"
)

type request struct {
	Resource string             `json:"resource"`
	Cost     map[string]float64 `json:"cost"`
	Lease    bool               `json:"lease"`
	LeaseID  string             `json:"lease_id"`
	TTLMs    int64              `json:"ttl_ms"`
}

type server struct {
	store  Store
	limits map[string]Limit
	token  string
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	reply(w, code, map[string]string{"error": msg})
}

func (s *server) authed(r *http.Request) bool {
	return s.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Gatekeeper-Token")), []byte(s.token)) == 1
}

func (s *server) post(fn func(context.Context, request, Limit) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r) {
			fail(w, 401, "unauthorized")
			return
		}
		var q request
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&q); err != nil {
			fail(w, 400, "bad json")
			return
		}
		l, ok := s.limits[q.Resource]
		if !ok {
			fail(w, 400, "unknown resource")
			return
		}
		for m := range q.Cost {
			if l.PerMinute[m] <= 0 {
				fail(w, 400, "unknown metric "+m)
				return
			}
		}
		if q.TTLMs <= 0 {
			q.TTLMs = 60000
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		out, err := fn(ctx, q, l)
		if err != nil {
			log.Println("store error:", err)
			fail(w, 503, "store unavailable")
			return
		}
		reply(w, 200, out)
	}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /acquire", s.post(func(ctx context.Context, q request, l Limit) (any, error) {
		for m, c := range q.Cost {
			if c < 0 || c > l.PerMinute[m] {
				return Result{Reason: "cost_out_of_range:" + m}, nil
			}
		}
		lease := ""
		if q.Lease {
			b := make([]byte, 12)
			if _, err := rand.Read(b); err != nil {
				return nil, err
			}
			lease = hex.EncodeToString(b)
		}
		return s.store.Acquire(ctx, q.Resource, l, q.Cost, lease, q.TTLMs)
	}))
	mux.HandleFunc("POST /adjust", s.post(func(ctx context.Context, q request, l Limit) (any, error) {
		return map[string]bool{"ok": true}, s.store.Adjust(ctx, q.Resource, l, q.Cost)
	}))
	mux.HandleFunc("POST /renew", s.post(func(ctx context.Context, q request, _ Limit) (any, error) {
		ok, err := s.store.Renew(ctx, q.Resource, q.LeaseID, q.TTLMs)
		return map[string]bool{"ok": ok}, err
	}))
	mux.HandleFunc("POST /release", s.post(func(ctx context.Context, q request, _ Limit) (any, error) {
		return map[string]bool{"ok": true}, s.store.Release(ctx, q.Resource, q.LeaseID)
	}))
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r) {
			fail(w, 401, "unauthorized")
			return
		}
		out := map[string]any{}
		for name, l := range s.limits {
			st, err := s.store.State(r.Context(), name, l)
			if err != nil {
				fail(w, 503, "store unavailable")
				return
			}
			out[name] = st
		}
		reply(w, 200, out)
	})
	return mux
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	raw, err := os.ReadFile(env("LIMITS_FILE", "limits.json"))
	if err != nil {
		log.Fatal(err)
	}
	limits := map[string]Limit{}
	if err := json.Unmarshal(raw, &limits); err != nil {
		log.Fatal(err)
	}
	var store Store = NewMemoryStore()
	mode := "memory"
	if url := os.Getenv("REDIS_URL"); url != "" {
		if store, err = NewRedisStore(url); err != nil {
			log.Fatal("redis: ", err)
		}
		mode = "redis"
	}
	s := &server{store, limits, os.Getenv("GATEKEEPER_TOKEN")}
	addr := env("ADDR", "127.0.0.1:8081")
	log.Printf("gatekeeper on %s (%s store)", addr, mode)
	log.Fatal((&http.Server{Addr: addr, Handler: s.routes(), ReadHeaderTimeout: 5 * time.Second}).ListenAndServe())
}
