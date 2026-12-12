package waxlabel_test

import (
	"encoding/binary"
	"slices"
	"testing"

	wl "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/internal/testfile"
)

// endedByEmptyPage returns stream ended as liquidsoap ends an Opus link: its last page gives up
// the end-of-stream flag to a page of no segments behind it, at one past its last position.
func endedByEmptyPage(stream []byte) []byte {
	pages := oggPages(stream)
	last := pages[len(pages)-1]
	out := editPages(stream, func(i int, page []byte) {
		if i == len(pages)-1 {
			page[5] &^= 0x04
		}
	})
	serial := binary.LittleEndian.Uint32(stream[last.off+14:])
	return append(out, testfile.OggEmptyPage(0x04, last.granule+1, serial, last.seq+1)...)
}

// A page no packet ends on states no position, whatever its granule field holds: a stream ended
// by an empty page at one past its last position is as long as without it, alone and as each link
// of a chain.
func TestOggEmptyLastPageAddsNoSample(t *testing.T) {
	for _, pair := range oggChainPairs {
		first, second := readFixture(t, pair[0]), readFixture(t, pair[1])
		alone := mustParseBytes(t, first).Properties().First()
		doc := mustParseBytes(t, endedByEmptyPage(first))
		if got := doc.Properties().First(); got.TotalSamples != alone.TotalSamples || got.Duration != alone.Duration {
			t.Errorf("%s: %d samples, %v; want %d, %v", pair[0], got.TotalSamples, got.Duration, alone.TotalSamples, alone.Duration)
		}
		if len(doc.Warnings()) != len(mustParseBytes(t, first).Warnings()) {
			t.Errorf("%s: warnings %v", pair[0], doc.Warnings())
		}
		want := alone.TotalSamples + mustParseBytes(t, second).Properties().First().TotalSamples
		chain := mustParseBytes(t, slices.Concat(endedByEmptyPage(first), endedByEmptyPage(second)))
		if got := chain.Properties().First().TotalSamples; got != want {
			t.Errorf("%s in a chain: %d samples, want %d", pair[0], got, want)
		}
	}
}

// cutToHeader returns stream with the body of its last page gone and the header left, as
// liquidsoap's Ogg FLAC ends a link before the next one begins.
func cutToHeader(stream []byte) []byte {
	pages := oggPages(stream)
	last := pages[len(pages)-1]
	return slices.Clone(stream[:last.off+27+int(stream[last.off+26])])
}

// A link ending in the header of a page whose body is gone, the next link beginning inside the
// bytes the header claims, ends with the page before: the header's checksum fails over those bytes,
// so it is no page, and the next link reads from its first page. The header is a gap, warned in the
// first link and a later link's own.
func TestOggLinkEndingInAHeaderOnlyPage(t *testing.T) {
	for _, pair := range oggChainPairs {
		first, second := readFixture(t, pair[0]), readFixture(t, pair[1])
		third := withSerial(second, 0x7E57)
		pages := oggPages(first)
		samples := func(b []byte) uint64 { return mustParseBytes(t, b).Properties().First().TotalSamples }
		short, rest := samples(first[:pages[len(pages)-1].off]), samples(second)
		cut := cutToHeader(first)
		if claimed := pagesEnd(pages) - len(cut); claimed >= len(second) || string(second[claimed:claimed+4]) == "OggS" {
			t.Fatalf("setup: %s's cut page claims %d bytes of the link behind it", pair[0], claimed)
		}
		for _, c := range []struct {
			name    string
			data    []byte
			samples uint64
			gap     bool
		}{
			{"first link", slices.Concat(cut, second), short + rest, true},
			{"middle link", slices.Concat(second, cut, third), rest + short + rest, false},
		} {
			doc := mustParseBytes(t, c.data)
			if got := doc.Properties().First().TotalSamples; got != c.samples {
				t.Errorf("%s, %s: %d samples, want %d", pair[0], c.name, got, c.samples)
			}
			if hasWarning(doc, wl.WarnPageGap) != c.gap || hasWarning(doc, wl.WarnTrailingBytes) || hasWarning(doc, wl.WarnTruncatedAudio) {
				t.Errorf("%s, %s: warnings %v, want page-gap %v and no trailing-bytes or truncated-audio", pair[0], c.name, doc.Warnings(), c.gap)
			}
		}
	}
}
