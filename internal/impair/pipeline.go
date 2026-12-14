package impair

import (
	"fmt"
	"math/rand"
	"time"
)

const defaultReorderHold = 3 * time.Millisecond

type DirectionConfig struct {
	DropProbability      float64       `yaml:"drop_probability"`
	DuplicateProbability float64       `yaml:"duplicate_probability"`
	ReorderProbability   float64       `yaml:"reorder_probability"`
	ReorderHold          time.Duration `yaml:"reorder_hold"`
	Latency              time.Duration `yaml:"latency"`
	Jitter               time.Duration `yaml:"jitter"`
	BandwidthBytesPerSec int64         `yaml:"bandwidth_bytes_per_sec"`
}

type Profile struct {
	Name     string          `yaml:"name"`
	Seed     int64           `yaml:"seed"`
	ToServer DirectionConfig `yaml:"to_server"`
	ToClient DirectionConfig `yaml:"to_client"`
}

type Pipeline struct {
	cfg            DirectionConfig
	rng            *rand.Rand
	hooks          Hooks
	queue          packetHeap
	held           heldPacket
	hasHeld        bool
	nextSeq        uint64
	bandwidthReady time.Time
}

type Hooks struct {
	OnDrop      func()
	OnDuplicate func()
	OnReorder   func()
	OnDelay     func(time.Duration)
}

type heldPacket struct {
	data      []byte
	releaseAt time.Time
}

type scheduledPacket struct {
	data      []byte
	releaseAt time.Time
	seq       uint64
}

type packetHeap []scheduledPacket

func PassthroughProfile() Profile {
	return Profile{Name: "passthrough"}
}

func NormalizeProfile(profile Profile) (Profile, error) {
	if profile == (Profile{}) {
		profile = PassthroughProfile()
	}
	if profile.Name == "" {
		profile.Name = "custom"
	}
	if err := profile.Validate(); err != nil {
		return Profile{}, err
	}
	return profile, nil
}

func (p Profile) Validate() error {
	if err := p.ToServer.Validate("to_server"); err != nil {
		return err
	}
	if err := p.ToClient.Validate("to_client"); err != nil {
		return err
	}
	return nil
}

func (c DirectionConfig) Validate(field string) error {
	switch {
	case c.DropProbability < 0 || c.DropProbability > 1:
		return fmt.Errorf("impair: %s.drop_probability must be between 0 and 1", field)
	case c.DuplicateProbability < 0 || c.DuplicateProbability > 1:
		return fmt.Errorf("impair: %s.duplicate_probability must be between 0 and 1", field)
	case c.ReorderProbability < 0 || c.ReorderProbability > 1:
		return fmt.Errorf("impair: %s.reorder_probability must be between 0 and 1", field)
	case c.ReorderHold < 0:
		return fmt.Errorf("impair: %s.reorder_hold must be non-negative", field)
	case c.Latency < 0:
		return fmt.Errorf("impair: %s.latency must be non-negative", field)
	case c.Jitter < 0:
		return fmt.Errorf("impair: %s.jitter must be non-negative", field)
	case c.BandwidthBytesPerSec < 0:
		return fmt.Errorf("impair: %s.bandwidth_bytes_per_sec must be non-negative", field)
	default:
		return nil
	}
}

func NewPipeline(cfg DirectionConfig, seed int64) (*Pipeline, error) {
	return NewPipelineWithHooks(cfg, seed, Hooks{})
}

func NewPipelineWithHooks(cfg DirectionConfig, seed int64, hooks Hooks) (*Pipeline, error) {
	if err := cfg.Validate("direction"); err != nil {
		return nil, err
	}
	return &Pipeline{
		cfg:   cfg,
		rng:   rand.New(rand.NewSource(seed)),
		hooks: hooks,
	}, nil
}

func (p *Pipeline) Enqueue(now time.Time, data []byte) {
	if p == nil {
		return
	}
	p.flushExpiredHeld(now)
	if p.roll(p.cfg.DropProbability) {
		if p.hooks.OnDrop != nil {
			p.hooks.OnDrop()
		}
		return
	}

	copies := 1
	if p.roll(p.cfg.DuplicateProbability) {
		copies++
		if p.hooks.OnDuplicate != nil {
			p.hooks.OnDuplicate()
		}
	}
	for range copies {
		p.enqueueCopy(now, data)
	}
}

func (p *Pipeline) Flush(now time.Time) {
	if p == nil || !p.hasHeld {
		return
	}
	p.schedule(now, p.takeHeld().data)
}

func (p *Pipeline) NextWake() (time.Time, bool) {
	if p == nil {
		return time.Time{}, false
	}
	var next time.Time
	if p.hasHeld {
		next = p.held.releaseAt
	}
	if len(p.queue) > 0 {
		queued := p.queue[0].releaseAt
		if next.IsZero() || queued.Before(next) {
			next = queued
		}
	}
	if next.IsZero() {
		return time.Time{}, false
	}
	return next, true
}

func (p *Pipeline) ReleaseReady(now time.Time) [][]byte {
	return p.AppendReady(nil, now)
}

// AppendReady appends every packet whose release time has passed to dst and
// returns the extended slice. Callers on a hot path pass a reused dst[:0] so
// draining the pipeline does not allocate a fresh slice per call.
func (p *Pipeline) AppendReady(dst [][]byte, now time.Time) [][]byte {
	if p == nil {
		return dst
	}
	p.flushExpiredHeld(now)

	ready := dst
	for len(p.queue) > 0 {
		next := p.queue[0]
		if next.releaseAt.After(now) {
			break
		}
		ready = append(ready, p.queue.pop().data)
	}
	return ready
}

func (p *Pipeline) enqueueCopy(now time.Time, data []byte) {
	if !p.hasHeld && p.roll(p.cfg.ReorderProbability) {
		if p.hooks.OnReorder != nil {
			p.hooks.OnReorder()
		}
		p.held = heldPacket{
			data:      data,
			releaseAt: now.Add(p.reorderHold()),
		}
		p.hasHeld = true
		return
	}
	if p.hasHeld {
		p.schedule(now, data)
		p.schedule(now, p.takeHeld().data)
		return
	}
	p.schedule(now, data)
}

func (p *Pipeline) flushExpiredHeld(now time.Time) {
	if !p.hasHeld || p.held.releaseAt.After(now) {
		return
	}
	held := p.takeHeld()
	p.schedule(held.releaseAt, held.data)
}

// takeHeld returns the held packet and clears the slot. The packet is stored
// inline (not behind a pointer) so a reorder does not cost an allocation.
func (p *Pipeline) takeHeld() heldPacket {
	held := p.held
	p.held = heldPacket{}
	p.hasHeld = false
	return held
}

func (p *Pipeline) schedule(now time.Time, data []byte) {
	releaseAt := now
	if p.cfg.Latency > 0 {
		releaseAt = releaseAt.Add(p.cfg.Latency)
	}
	if p.cfg.Jitter > 0 {
		releaseAt = releaseAt.Add(time.Duration(p.rng.Int63n(int64(p.cfg.Jitter) + 1)))
	}
	if p.cfg.BandwidthBytesPerSec > 0 {
		if p.bandwidthReady.After(releaseAt) {
			releaseAt = p.bandwidthReady
		}
		releaseAt = releaseAt.Add(transmitDuration(len(data), p.cfg.BandwidthBytesPerSec))
		p.bandwidthReady = releaseAt
	}
	if p.hooks.OnDelay != nil {
		p.hooks.OnDelay(releaseAt.Sub(now))
	}

	p.queue.push(scheduledPacket{
		data:      data,
		releaseAt: releaseAt,
		seq:       p.nextSeq,
	})
	p.nextSeq++
}

func (p *Pipeline) reorderHold() time.Duration {
	if p.cfg.ReorderHold > 0 {
		return p.cfg.ReorderHold
	}
	return defaultReorderHold
}

func (p *Pipeline) roll(prob float64) bool {
	switch {
	case prob <= 0:
		return false
	case prob >= 1:
		return true
	default:
		return p.rng.Float64() < prob
	}
}

func transmitDuration(size int, bytesPerSecond int64) time.Duration {
	if size <= 0 || bytesPerSecond <= 0 {
		return 0
	}
	numerator := int64(size) * int64(time.Second)
	rounded := (numerator + bytesPerSecond - 1) / bytesPerSecond
	if rounded == 0 {
		rounded = 1
	}
	return time.Duration(rounded)
}

// packetHeap is a binary min-heap ordered by (releaseAt, seq). It is typed
// rather than built on container/heap so that push/pop do not box every
// scheduledPacket into an interface (one heap allocation per packet).
func (h packetHeap) less(i, j int) bool {
	if h[i].releaseAt.Equal(h[j].releaseAt) {
		return h[i].seq < h[j].seq
	}
	return h[i].releaseAt.Before(h[j].releaseAt)
}

func (h *packetHeap) push(item scheduledPacket) {
	*h = append(*h, item)
	q := *h
	for i := len(q) - 1; i > 0; {
		parent := (i - 1) / 2
		if !q.less(i, parent) {
			break
		}
		q[i], q[parent] = q[parent], q[i]
		i = parent
	}
}

func (h *packetHeap) pop() scheduledPacket {
	q := *h
	last := len(q) - 1
	top := q[0]
	q[0] = q[last]
	q[last] = scheduledPacket{} // drop the reference so the buffer can be collected
	q = q[:last]
	for i := 0; ; {
		left := 2*i + 1
		if left >= len(q) {
			break
		}
		child := left
		if right := left + 1; right < len(q) && q.less(right, left) {
			child = right
		}
		if !q.less(child, i) {
			break
		}
		q[i], q[child] = q[child], q[i]
		i = child
	}
	*h = q
	return top
}
