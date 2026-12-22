package adapter

import (
	"fmt"
	"math"
	"sync"
	"time"
)

const (
	rateWindow   = 10 * time.Second
	rateInterval = 100 * time.Millisecond
)

type rateBucket struct {
	at    time.Duration
	bytes int64
}

// The queue transfers one file at a time. A new HTTP response starts a new
// measurement, even when it resumes the same file.
type transferMeter struct {
	mu      sync.Mutex
	id      string
	started time.Time
	last    time.Time
	offset  int64
	buckets [rateWindow/rateInterval + 1]rateBucket
}

func (m *transferMeter) start(id string, offset int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.id = id
	m.reset(time.Now(), offset)
}

func (m *transferMeter) reset(now time.Time, offset int64) {
	m.started, m.last, m.offset = now, now, offset
	clear(m.buckets[:])
}

func (m *transferMeter) record(offset int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if now.Sub(m.last) >= rateWindow {
		m.reset(now, offset)
		return
	}
	// Count deltas so a burst expires even if no writes follow for several seconds.
	at := now.Sub(m.started)
	b := &m.buckets[int(at/rateInterval)%len(m.buckets)]
	if at-b.at >= rateWindow {
		b.bytes = 0
	}
	b.at = at
	b.bytes += offset - m.offset
	m.last, m.offset = now, offset
}

func (m *transferMeter) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.id = ""
}

// During warm-up, measure through the last write. Include idle time after a
// second without a write, and always expire old bytes at the time of the poll.
func (m *transferMeter) snapshot() (id string, offset int64, rate float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.id == "" {
		return "", 0, 0
	}
	now := time.Now()
	if now.Sub(m.last) >= rateWindow {
		return m.id, m.offset, 0
	}
	elapsed := m.last.Sub(m.started)
	if now.Sub(m.last) >= time.Second {
		elapsed = now.Sub(m.started)
	}
	if elapsed >= time.Second {
		cutoff := now.Sub(m.started) - rateWindow
		var bytes int64
		for _, b := range m.buckets {
			if b.at > cutoff {
				bytes += b.bytes
			}
		}
		rate = float64(bytes) / min(elapsed, rateWindow).Seconds()
	}
	return m.id, m.offset, rate
}

func (j Job) queuedBytes() int64 {
	// A complete part can be validated locally even without a range validator.
	if j.Downloaded >= j.Size {
		return 0
	}
	if j.Validator == "" {
		return j.Size
	}
	return j.Size - j.Downloaded
}

// Overlay live bytes on this request's SQLite snapshot. The active transfer
// finishes first even if an earlier job was just resumed.
func (m *transferMeter) apply(jobs []Job) (rate, activeLeft float64) {
	id, offset, rate := m.snapshot()
	if id == "" {
		return 0, 0
	}
	for i, j := range jobs {
		if j.ID != id || j.Status != "Downloading" || j.Archived {
			continue
		}
		jobs[i].Downloaded = offset
		if offset < j.Size {
			return rate, float64(j.Size - offset)
		}
		break
	}
	return 0, 0
}

func speedText(rate float64) string {
	// SABnzbd uses whole bytes or KiB, then one decimal for larger units.
	units := [...]string{"", " K", " M", " G", " T", " P"}
	i, precision := 0, 0
	for i < len(units)-1 {
		scale := math.Pow10(precision)
		if math.RoundToEven(rate*scale) < 1024*scale {
			break
		}
		rate /= 1024
		i++
		if i >= 2 {
			precision = 1
		}
	}
	return fmt.Sprintf("%.*f%s", precision, rate, units[i])
}

type queueEstimate struct {
	bytes float64
	wait  time.Duration
}

func (e queueEstimate) timeLeft(rate float64) string {
	if rate <= 0 {
		return "0:00:00"
	}
	seconds := math.Ceil(e.bytes/rate + e.wait.Seconds())
	// Keep even extreme advertised sizes within the Arr clients' TimeSpan range.
	const maxSeconds = math.MaxInt64 / 10_000_000
	if seconds > maxSeconds {
		return "0:00:00"
	}
	s := int64(seconds)
	if s >= 86400 {
		return fmt.Sprintf("%d:%02d:%02d:%02d", s/86400, s/3600%24, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
}
