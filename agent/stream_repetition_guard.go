package agent

import (
	"bytes"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/ai"
)

const (
	streamRepWindowBytes       = 16 * 1024
	streamRepAnchorBytes       = 24
	streamRepMinPeriodBytes    = 48
	streamRepLongPeriodBytes   = 120
	streamRepMaxPeriodBytes    = 2048
	streamRepCheckStrideBytes  = 48
	streamRepMinAlnumChars     = 24
	streamRepMinUniqueBytes    = 12
	streamRepThinkingShortReps = 5 // >=5 consecutive repeats for 48..119B blocks in thinking
	streamRepThinkingLongReps  = 4 // >=4 consecutive repeats for >=120B blocks in thinking
	streamRepTextShortReps     = 8 // stricter for text (code/tables/fixtures): >=8 for 48..119B
	streamRepTextLongReps      = 6 // stricter for text: >=6 for >=120B
)

type streamRepChannel struct {
	kind             string // "thinking" or "text"
	shortReps        int
	longReps         int
	lastContentIndex int
	buf              []byte
	sinceLastCheck   int
}

type streamRepHit struct {
	kind         string
	contentIndex int
	periodBytes  int
	repeats      int
	repeatedUnit string
}

// streamRepetitionGuard detects degenerate thinking or text repetition loops
// mid-stream so µPi can abort the provider stream early and strip the repeated
// tail before it poisons subsequent turns in the session transcript.
type streamRepetitionGuard struct {
	thinking streamRepChannel
	text     streamRepChannel
}

func newStreamRepetitionGuard(cfg *LoopDetectorConfig) *streamRepetitionGuard {
	if cfg == nil {
		return nil
	}
	return &streamRepetitionGuard{
		thinking: streamRepChannel{
			kind:             "thinking",
			shortReps:        streamRepThinkingShortReps,
			longReps:         streamRepThinkingLongReps,
			lastContentIndex: -1,
		},
		text: streamRepChannel{
			kind:             "text",
			shortReps:        streamRepTextShortReps,
			longReps:         streamRepTextLongReps,
			lastContentIndex: -1,
		},
	}
}

func (g *streamRepetitionGuard) observeThinking(contentIndex int, delta string) (streamRepHit, bool) {
	if g == nil || delta == "" {
		return streamRepHit{}, false
	}
	return g.thinking.appendAndCheck(contentIndex, delta)
}

func (g *streamRepetitionGuard) observeText(contentIndex int, delta string) (streamRepHit, bool) {
	if g == nil || delta == "" {
		return streamRepHit{}, false
	}
	return g.text.appendAndCheck(contentIndex, delta)
}

func (c *streamRepChannel) appendAndCheck(contentIndex int, delta string) (streamRepHit, bool) {
	if c.lastContentIndex != contentIndex {
		c.lastContentIndex = contentIndex
		c.buf = c.buf[:0]
		c.sinceLastCheck = 0
	}
	c.buf = append(c.buf, delta...)
	if len(c.buf) > streamRepWindowBytes {
		excess := len(c.buf) - streamRepWindowBytes
		copy(c.buf, c.buf[excess:])
		c.buf = c.buf[:streamRepWindowBytes]
	}
	c.sinceLastCheck += len(delta)
	if c.sinceLastCheck < streamRepCheckStrideBytes && !strings.ContainsRune(delta, '\n') {
		return streamRepHit{}, false
	}
	c.sinceLastCheck = 0
	return c.detectTailLoop()
}

func (c *streamRepChannel) detectTailLoop() (streamRepHit, bool) {
	n := len(c.buf)
	minNeeded := streamRepMinPeriodBytes * min(c.shortReps, c.longReps)
	if n < minNeeded || n < streamRepAnchorBytes+streamRepMinPeriodBytes {
		return streamRepHit{}, false
	}
	anchor := c.buf[n-streamRepAnchorBytes:]
	searchEnd := n - streamRepAnchorBytes
	searchStart := max(0, searchEnd-streamRepMaxPeriodBytes)

	for searchEnd > searchStart {
		rel := bytes.LastIndex(c.buf[searchStart:searchEnd], anchor)
		if rel < 0 {
			break
		}
		matchPos := searchStart + rel
		period := (n - streamRepAnchorBytes) - matchPos
		if period >= streamRepMinPeriodBytes && period <= streamRepMaxPeriodBytes {
			reqReps := c.shortReps
			if period >= streamRepLongPeriodBytes {
				reqReps = c.longReps
			}
			if n >= period*reqReps {
				unit := c.buf[n-period:]
				if isMeaningfulRepetitionUnit(unit) {
					reps := 1
					for offset := n - 2*period; offset >= 0; offset -= period {
						if bytes.Equal(c.buf[offset:offset+period], unit) {
							reps++
						} else {
							break
						}
					}
					if reps >= reqReps {
						return streamRepHit{
							kind:         c.kind,
							contentIndex: c.lastContentIndex,
							periodBytes:  period,
							repeats:      reps,
							repeatedUnit: string(unit),
						}, true
					}
				}
			}
		}
		searchEnd = matchPos
	}
	return streamRepHit{}, false
}

// isMeaningfulRepetitionUnit filters out formatting dividers, whitespace padding,
// and low-entropy ASCII art so legitimate tables/code never trigger false positives.
func isMeaningfulRepetitionUnit(unit []byte) bool {
	if len(unit) < streamRepMinPeriodBytes {
		return false
	}
	var seen [256]bool
	uniqueBytes := 0
	alnum := 0
	for i := 0; i < len(unit); {
		b := unit[i]
		if !seen[b] {
			seen[b] = true
			uniqueBytes++
		}
		r, size := utf8.DecodeRune(unit[i:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			alnum++
		}
		i += size
	}
	return alnum >= streamRepMinAlnumChars && uniqueBytes >= streamRepMinUniqueBytes
}

// trimRepetitionTail strips the repeated copies from the last matching content
// block of msg (keeping at most 1 copy + a brief marker) so the poisoned loop
// tail does not stay in the session transcript and re-trigger on the next turn.
func trimRepetitionTail(msg *AssistantMessage, hit streamRepHit) {
	if msg == nil || hit.periodBytes <= 0 || hit.repeats < 2 {
		return
	}
	trimBytes := hit.periodBytes * (hit.repeats - 1)
	marker := fmt.Sprintf("\n[stopped: repeated %s loop detected (%d× %dB) and trimmed]", hit.kind, hit.repeats, hit.periodBytes)
	trimStr := func(s string) string {
		if len(s) <= trimBytes {
			return strings.TrimSpace(marker)
		}
		cut := len(s) - trimBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return strings.TrimRight(s[:cut], " \t\r\n") + marker
	}

	if hit.contentIndex >= 0 && hit.contentIndex < len(msg.Content) {
		switch blk := msg.Content[hit.contentIndex].(type) {
		case ai.ThinkingContent:
			if hit.kind == "thinking" {
				blk.Thinking = trimStr(blk.Thinking)
				msg.Content[hit.contentIndex] = blk
				return
			}
		case ai.TextContent:
			if hit.kind == "text" {
				blk.Text = trimStr(blk.Text)
				msg.Content[hit.contentIndex] = blk
				return
			}
		}
	}
	for i := len(msg.Content) - 1; i >= 0; i-- {
		switch blk := msg.Content[i].(type) {
		case ai.ThinkingContent:
			if hit.kind == "thinking" {
				blk.Thinking = trimStr(blk.Thinking)
				msg.Content[i] = blk
				return
			}
		case ai.TextContent:
			if hit.kind == "text" {
				blk.Text = trimStr(blk.Text)
				msg.Content[i] = blk
				return
			}
		}
	}
}
