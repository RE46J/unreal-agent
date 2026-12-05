package responsesapi

import (
	"bytes"
	"encoding/json/jsontext"
	"io"
	"math"
	"strconv"
)

const (
	attributionMember       = "attribution"
	attributionTotalsMember = "attribution_totals"
)

// summarizeAttribution replaces the "attribution" member of a usage object
// with "attribution_totals". Codex attributes the usage counters to each input
// item and request field, one entry per item of the context, so the member
// grows with the context, and Unreal reads none of its entries. The totals
// keep, for each group of entries (such as "items" and "request_fields"), the
// number of entries and the sum of each of their integer counters, so the sums
// over all groups still equal the usage's own counters. Nested detail of an
// entry, such as the counters of each content part, which add up to the
// entry's own, is dropped. The names and values of the other members are
// copied byte for byte.
//
// Raw is returned as it is when it has no attribution, or when an attribution
// of another shape cannot be totaled exactly.
func summarizeAttribution(raw jsontext.Value) jsontext.Value {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	if !readDelimiter(dec, '{') {
		return raw
	}
	summarized := jsontext.Value{'{'}
	found := false
	for dec.PeekKind() != '}' {
		quoted, err := dec.ReadValue()
		if err != nil {
			return raw
		}
		name, err := jsontext.AppendUnquote(nil, quoted)
		if err != nil || string(name) == attributionTotalsMember {
			return raw
		}
		if len(summarized) > 1 {
			summarized = append(summarized, ',')
		}
		attribution := string(name) == attributionMember
		if attribution {
			summarized = append(summarized, `"`+attributionTotalsMember+`"`...)
		} else {
			summarized = append(summarized, quoted...)
		}
		value, err := dec.ReadValue()
		if err != nil {
			return raw
		}
		if attribution {
			totals, ok := attributionTotals(value)
			if !ok {
				return raw
			}
			value, found = totals, true
		}
		summarized = append(append(summarized, ':'), value...)
	}
	if !readDelimiter(dec, '}') || !found {
		return raw
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		return raw
	}
	return append(summarized, '}')
}

type counterSum struct {
	name string
	sum  int64
}

// attributionTotals totals each group of an attribution object. It reports
// false unless every group is an object of entries, every entry is an object,
// and every scalar member of an entry is an integer whose sum fits an int64.
func attributionTotals(attribution jsontext.Value) (jsontext.Value, bool) {
	dec := jsontext.NewDecoder(bytes.NewReader(attribution))
	if !readDelimiter(dec, '{') {
		return nil, false
	}
	totals := jsontext.Value{'{'}
	for dec.PeekKind() != '}' {
		token, err := dec.ReadToken()
		if err != nil {
			return nil, false
		}
		group := token.String()
		if !readDelimiter(dec, '{') {
			return nil, false
		}
		var entries int64
		var sums []counterSum
		for dec.PeekKind() != '}' {
			if _, err := dec.ReadToken(); err != nil || !readDelimiter(dec, '{') {
				return nil, false
			}
			entries++
			for dec.PeekKind() != '}' {
				token, err := dec.ReadToken()
				if err != nil {
					return nil, false
				}
				counter := token.String()
				switch dec.PeekKind() {
				case '0':
					number, err := dec.ReadValue()
					if err != nil {
						return nil, false
					}
					n, err := strconv.ParseInt(string(number), 10, 64)
					if err != nil {
						return nil, false
					}
					index := len(sums)
					for i := range sums {
						if sums[i].name == counter {
							index = i
							break
						}
					}
					if index == len(sums) {
						sums = append(sums, counterSum{name: counter})
					}
					if s := sums[index].sum; n > 0 && s > math.MaxInt64-n || n < 0 && s < math.MinInt64-n {
						return nil, false
					}
					sums[index].sum += n
				case '[', '{':
					if err := dec.SkipValue(); err != nil {
						return nil, false
					}
				default:
					return nil, false
				}
			}
			if !readDelimiter(dec, '}') {
				return nil, false
			}
		}
		if !readDelimiter(dec, '}') {
			return nil, false
		}
		if len(totals) > 1 {
			totals = append(totals, ',')
		}
		if totals, err = jsontext.AppendQuote(totals, group); err != nil {
			return nil, false
		}
		totals = strconv.AppendInt(append(totals, `:{"count":`...), entries, 10)
		totals = append(totals, `,"sum":{`...)
		for i, s := range sums {
			if i > 0 {
				totals = append(totals, ',')
			}
			if totals, err = jsontext.AppendQuote(totals, s.name); err != nil {
				return nil, false
			}
			totals = strconv.AppendInt(append(totals, ':'), s.sum, 10)
		}
		totals = append(totals, "}}"...)
	}
	if !readDelimiter(dec, '}') {
		return nil, false
	}
	return append(totals, '}'), true
}

func readDelimiter(dec *jsontext.Decoder, kind jsontext.Kind) bool {
	token, err := dec.ReadToken()
	return err == nil && token.Kind() == kind
}
