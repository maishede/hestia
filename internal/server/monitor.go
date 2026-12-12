package server

import (
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type traffic struct {
	mu      sync.Mutex
	devices map[string]*clientStats
}
type clientStats struct {
	last   time.Time
	active int
	bytes  atomic.Int64
}
type measuredWriter struct {
	http.ResponseWriter
	stats *clientStats
}

func (w measuredWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w measuredWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.stats.bytes.Add(int64(n))
	return n, err
}
func (s *Server) measure(w http.ResponseWriter, r *http.Request) {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	m := &s.traffic
	m.mu.Lock()
	if m.devices == nil {
		m.devices = map[string]*clientStats{}
	}
	c := m.devices[ip]
	if c == nil {
		if len(m.devices) >= 256 {
			for addr, entry := range m.devices {
				if entry.active == 0 {
					delete(m.devices, addr)
					break
				}
			}
		}
		c = &clientStats{}
		m.devices[ip] = c
	}
	c.active++
	m.mu.Unlock()
	defer func() { m.mu.Lock(); c.active--; c.last = time.Now(); m.mu.Unlock() }()
	s.mux.ServeHTTP(measuredWriter{w, c}, r)
}

func (s *Server) Monitor() map[string]any {
	m := &s.traffic
	devices := map[string]int64{}
	m.mu.Lock()
	for addr, c := range m.devices {
		if c.active > 0 || time.Since(c.last) < 2*time.Minute {
			devices[addr] = c.bytes.Load()
		}
	}
	m.mu.Unlock()
	jobs := map[string]string{}
	s.tr.mu.Lock()
	for sid, session := range s.tr.sessions {
		jobs[sid] = session.MediaID
	}
	s.tr.mu.Unlock()
	for sid, id := range jobs {
		if media, ok := s.store.GetMedia(id); ok {
			jobs[sid] = media.Name
		}
	}
	return map[string]any{"devices": devices, "jobs": jobs}
}
