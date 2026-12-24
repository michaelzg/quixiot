package impair

import (
	"fmt"
	"math"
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
	cfg     DirectionConfig
	rng     *rand.Rand
	hooks   Hooks
	queue   packetHeap
	held    heldPacket
	hasHeld bool
	nextSeq uint64

	// Times are kept internally as nanosecond offsets from epoch (the first
	// time the pipeline sees). Integer compares are cheaper than time.Time
	// compares in the heap, and the heap entries shrink by 16 bytes.
	// time.Time.Sub uses the monotonic clock when both readings carry one,
	// so offsets are immune to wall-clock steps.
	epoch          time.Time
	epochSet       bool
	bandwidthReady int64
}

type Hooks struct {
	OnDrop      func()
	OnDuplicate func()
	OnReorder   func()
	OnDelay     func(time.Duration)
}

type heldPacket struct {
	data      []byte
	releaseAt int64
}

type scheduledPacket struct {
	data      []byte
	releaseAt int64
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
		cfg:            cfg,
		rng:            rand.New(rand.NewSource(seed)),
		hooks:          hooks,
		bandwidthReady: math.MinInt64,
	}, nil
}

// Passthrough reports whether the pipeline applies no impairment at all, in
// which case callers may forward packets directly and skip scheduling.
func (p *Pipeline) Passthrough() bool {
	return p == nil || p.cfg == DirectionConfig{}
}

// offset converts t to nanoseconds since the pipeline epoch.
func (p *Pipeline) offset(t time.Time) int64 {
	if !p.epochSet {
		p.epoch = t
		p.epochSet = true
	}
	return int64(t.Sub(p.epoch))
}

func (p *Pipeline) timeAt(offset int64) time.Time {
	return p.epoch.Add(time.Duration(offset))
}

// Enqueue takes ownership of data. Each slice later returned by AppendReady
// or ReleaseReady is distinct, so the caller may reuse it once written.
func (p *Pipeline) Enqueue(now time.Time, data []byte) {
	if p == nil {
		return
	}
	nowOff := p.offset(now)
	p.flushExpiredHeld(nowOff)
	if p.roll(p.cfg.DropProbability) {
		if p.hooks.OnDrop != nil {
			p.hooks.OnDrop()
		}
		return
	}

	duplicate := p.roll(p.cfg.DuplicateProbability)
	p.enqueueCopy(nowOff, data)
	if duplicate {
		if p.hooks.OnDuplicate != nil {
			p.hooks.OnDuplicate()
		}
		// The duplicate gets its own buffer so that every slice released by
		// the pipeline has exactly one owner, which lets callers recycle
		// buffers after writing them.
		p.enqueueCopy(nowOff, append([]byte(nil), data...))
	}
}

func (p *Pipeline) Flush(now time.Time) {
	if p == nil || !p.hasHeld {
		return
	}
	p.schedule(p.offset(now), p.takeHeld().data)
}

func (p *Pipeline) NextWake() (time.Time, bool) {
	if p == nil {
		return time.Time{}, false
	}
	switch {
	case p.hasHeld && len(p.queue) > 0:
		return p.timeAt(min(p.held.releaseAt, p.queue[0].releaseAt)), true
	case p.hasHeld:
		return p.timeAt(p.held.releaseAt), true
	case len(p.queue) > 0:
		return p.timeAt(p.queue[0].releaseAt), true
	default:
		return time.Time{}, false
	}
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
	nowOff := p.offset(now)
	p.flushExpiredHeld(nowOff)

	ready := dst
	for len(p.queue) > 0 {
		if p.queue[0].releaseAt > nowOff {
			break
		}
		ready = append(ready, p.queue.pop().data)
	}
	return ready
}

func (p *Pipeline) enqueueCopy(now int64, data []byte) {
	if !p.hasHeld && p.roll(p.cfg.ReorderProbability) {
		if p.hooks.OnReorder != nil {
			p.hooks.OnReorder()
		}
		p.held = heldPacket{
			data:      data,
			releaseAt: now + int64(p.reorderHold()),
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

func (p *Pipeline) flushExpiredHeld(now int64) {
	if !p.hasHeld || p.held.releaseAt > now {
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

func (p *Pipeline) schedule(now int64, data []byte) {
	releaseAt := now + int64(p.cfg.Latency)
	if p.cfg.Jitter > 0 {
		releaseAt += p.rng.Int63n(int64(p.cfg.Jitter) + 1)
	}
	if p.cfg.BandwidthBytesPerSec > 0 {
		releaseAt = max(releaseAt, p.bandwidthReady)
		releaseAt += int64(transmitDuration(len(data), p.cfg.BandwidthBytesPerSec))
		p.bandwidthReady = releaseAt
	}
	if p.hooks.OnDelay != nil {
		p.hooks.OnDelay(time.Duration(releaseAt - now))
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
	if h[i].releaseAt == h[j].releaseAt {
		return h[i].seq < h[j].seq
	}
	return h[i].releaseAt < h[j].releaseAt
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
