package unifiedexec

import "fmt"

// headTail is a capped byte buffer that keeps a stable prefix (the head)
// and the most recent suffix (the tail), dropping the middle once it holds
// more than max bytes; half the budget goes to each end. It is Codex's
// HeadTailBuffer (utils/head-tail-buffer).
type headTail struct {
	max     int
	head    []byte
	tail    []byte
	omitted int
	// ring backs a full tail: twice its budget, so dropping old bytes
	// is a reslice and the bytes kept move only once per budget's worth
	// of output (no allocation per push).
	ring []byte
}

func newHeadTail(max int) headTail { return headTail{max: max} }

func (b *headTail) headBudget() int { return b.max / 2 }
func (b *headTail) tailBudget() int { return b.max - b.max/2 }

// retained is the number of bytes held; omitted the number dropped from
// the middle; total both.
func (b *headTail) retained() int { return len(b.head) + len(b.tail) }
func (b *headTail) total() int    { return b.retained() + b.omitted }

// push appends p: the head fills first, the rest goes to the tail, whose
// oldest bytes are dropped to keep it within its budget.
func (b *headTail) push(p []byte) {
	b.pushTail(b.fillHead(p))
}

func (b *headTail) fillHead(p []byte) []byte {
	room := max(b.headBudget()-len(b.head), 0)
	if len(p) <= room {
		b.head = append(b.head, p...)
		return nil
	}
	b.head = append(b.head, p[:room]...)
	return p[room:]
}

func (b *headTail) pushTail(p []byte) {
	if len(p) == 0 {
		return
	}
	room := max(b.tailBudget()-len(b.tail), 0)
	excess := max(len(p)-room, 0)
	b.omitted += excess
	if excess <= len(b.tail) {
		b.tail = b.tail[excess:]
	} else {
		p = p[excess-len(b.tail):]
		b.tail = b.tail[:0]
	}
	if excess > 0 && len(b.tail)+len(p) > cap(b.tail) {
		// Full and out of room: move what is kept to the ring's start.
		if b.ring == nil {
			b.ring = make([]byte, 2*b.tailBudget())
		}
		n := copy(b.ring, b.tail)
		b.tail = b.ring[:n:len(b.ring)]
	}
	b.tail = append(b.tail, p...)
}

// pushBuffer appends a later buffer with the same budget, keeping the
// summary of the concatenated output (its omission count included).
func (b *headTail) pushBuffer(o headTail) {
	if b.total() == 0 && b.max == o.max {
		*b = o // nothing to keep: take it over (o is not used again)
		return
	}
	b.omitted += o.omitted
	var overflow []byte
	if len(b.head) == 0 {
		b.head = append(b.head, o.head...)
	} else {
		overflow = b.fillHead(o.head)
	}
	if len(o.tail) == o.tailBudget() && len(o.tail) > 0 {
		// A full source tail displaces the old tail and the unused source head.
		b.omitted += len(b.tail) + len(overflow)
		b.tail = append(b.tail[:0], o.tail...)
		return
	}
	b.pushTail(overflow)
	b.pushTail(o.tail)
}

// bytes is head then tail, without a marker for what was dropped.
func (b *headTail) bytes() []byte {
	out := make([]byte, 0, b.retained())
	return append(append(out, b.head...), b.tail...)
}

// withMarker is head, "\n... N bytes omitted ...\n", tail when bytes were
// dropped, else bytes().
func (b *headTail) withMarker() []byte {
	if b.omitted == 0 {
		return b.bytes()
	}
	marker := omissionMarker(b.omitted)
	out := make([]byte, 0, b.retained()+len(marker)+2)
	out = append(out, b.head...)
	out = append(out, '\n')
	out = append(out, marker...)
	out = append(out, '\n')
	return append(out, b.tail...)
}

func omissionMarker(n int) string { return fmt.Sprintf("... %d bytes omitted ...", n) }
