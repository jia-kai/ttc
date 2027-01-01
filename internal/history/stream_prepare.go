package history

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"ttc/internal/cas"
	"ttc/internal/history/capture"
	"ttc/internal/llm"
	"ttc/internal/messagestream"
	"ttc/internal/render"
)

// PreparedBoundary owns immutable artifact references and bounded presentation
// metadata. Prepare it before acquiring session routing/publication locks.
type PreparedBoundary struct {
	store                               *Store // Set only after the batch commits.
	generation                          uint64
	direction                           string
	attempt                             int
	raw, readable, expanded, prettyJSON string
	readableVersion                     int
	state                               string
	itemRefs                            string
	request                             int64
	actor, purpose                      string
	baseID                              int64
	base                                *boundaryBase
	deltaEmpty                          bool
}

// PrepareBoundary stores exact provider bytes, typed readable projections and
// generically indented JSON. History never interprets provider-native fields.
func (s *Store) PrepareBoundary(session string, request int64, event llm.BoundaryEvent) (PreparedBoundary, error) {
	p := PreparedBoundary{generation: s.gcGeneration.Load()}
	if !boundaryDirection(event.Direction) {
		return p, errors.New("invalid boundary direction")
	}
	if event.Attempt < 1 {
		return p, errors.New("boundary attempt must be positive")
	}
	if len(event.Payload) == 0 || int64(len(event.Payload)) > boundaryArtifactBytes {
		return p, errors.New("boundary requires a nonempty capture no larger than 256 MiB")
	}
	p.direction, p.attempt = event.Direction, event.Attempt
	p.request = request
	var tip int64
	if err := s.db.QueryRow(boundaryOwner, session, request, session).Scan(&p.actor, &p.purpose, new(string), new(int64), &tip); err != nil {
		return p, fmt.Errorf("check boundary request ownership: %w", err)
	}
	if event.Direction == "request" && p.purpose == "coding" {
		// The raw request normally matches admission exactly. Verify this before
		// sharing its manifest: retries and other providers may change the body.
		var id string
		err := s.db.QueryRow(`SELECT coalesce(json_extract(e.content_json,'$.native_manifest'),'')
 FROM model_requests r LEFT JOIN entries e ON e.id=r.admission_entry_id WHERE r.id=?`, request).Scan(&id)
		if err != nil {
			return p, err
		}
		if id != "" {
			manifest, err := capture.LoadManifest(s.cas, id)
			if err != nil {
				return p, err
			}
			if manifest.Bytes == len(event.Payload) && manifest.Hash == messagestream.Hash(event.Payload) {
				p.raw = id
			}
		}
	}
	text := "Readable inspection unavailable; see exact raw capture."
	var document llm.InspectionDocument
	if event.Inspection != nil {
		document = *event.Inspection
		if event.Direction == "response" && len(document.Sections) == 1 && document.Sections[0].Title == "Response" {
			// Grouped inspection already supplies the numbered response heading.
			// Copy the slice so presentation never mutates provider-owned metadata.
			document.Sections = append([]llm.InspectionSection(nil), document.Sections...)
			document.Sections[0].Title = ""
		}
		p.state = event.Inspection.State
		if p.state != "" && (event.Direction != "outcome" || p.state != "completed" && p.state != "failed" && p.state != "interrupted") {
			return p, errors.New("invalid inspection outcome state")
		}
		p.readableVersion = render.InspectionVersion
		if event.Direction != "request" || document.Items == nil {
			text = render.Inspection(document)
		}
	}
	var err error
	if event.Direction == "request" && document.Items != nil {
		err = s.prepareRequestItems(tip, event.Payload, document.Items, &p)
	} else {
		err = s.prepareDocument(event, document, text, &p)
	}
	if err != nil {
		return PreparedBoundary{}, err
	}
	p.store = s
	return p, nil
}

func (s *Store) prepareDocument(event llm.BoundaryEvent, document llm.InspectionDocument, text string, p *PreparedBoundary) error {
	if event.Direction == "request" {
		text = "Baseline reset: item references unavailable for this capture.\n" + text
	}
	return s.cas.Batch(func(w cas.Writer) error {
		var err error
		if p.raw == "" {
			p.raw, err = boundaryArtifact(w, event.Payload)
			if err != nil {
				return err
			}
		}
		p.readable, err = boundaryArtifact(w, []byte(text))
		if err != nil {
			return err
		}
		if event.Inspection != nil {
			p.expanded, err = boundaryArtifact(w, []byte(render.InspectionExpanded(document)))
			if err != nil {
				return err
			}
		}
		p.prettyJSON, err = boundaryArtifact(w, prettyBoundaryJSON(event.Payload, boundaryArtifactBytes))
		return err
	})
}

// prettyBoundaryJSON formats generic JSON without interpreting native fields.
// Formatting failure is display-only: malformed captures remain retained and
// must not turn a completed provider attempt into a retryable storage error.
func prettyBoundaryJSON(raw []byte, limit int64) []byte {
	const oversized = "Prettified JSON unavailable: formatted display exceeds the size limit. Exact original capture remains available in the raw view."
	// Bound indentation expansion before json.Indent allocates it. Counting all
	// input bytes plus possible inserted whitespace is conservative (existing
	// whitespace and empty containers may be counted twice), never an underestimate.
	// String contents are skipped; this scan does not extract provider fields.
	bound := int64(len(raw))
	if bound > limit {
		return []byte(oversized)
	}
	depth := int64(0)
	quoted, escaped := false, false
	for _, c := range raw {
		if quoted {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		switch c {
		case '"':
			quoted = true
		case '{', '[':
			depth++
			bound += 1 + 2*depth
		case '}', ']':
			if depth > 0 {
				depth--
			}
			bound += 1 + 2*depth
		case ',':
			bound += 1 + 2*depth
		case ':':
			bound++
		}
		if bound > limit {
			return []byte(oversized)
		}
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		return []byte("Prettified JSON unavailable: original capture is not valid JSON. Exact original bytes remain available in the raw view.")
	}
	if int64(out.Len()) > limit {
		return []byte(oversized)
	}
	return out.Bytes()
}
