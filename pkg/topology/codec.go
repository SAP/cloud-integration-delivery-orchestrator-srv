package topology

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"

	"gopkg.in/yaml.v3"
)

// Decoded is one parsed document. Errors are structural (the document cannot
// be applied); Warnings list fields that were not recognised and were ignored.
type Decoded struct {
	Doc      Document
	Errors   []Issue
	Warnings []Issue
}

// "line 7: field tenant not found in type db.TopologyMembers[string]"
var unknownFieldMsg = regexp.MustCompile(`^line (\d+): field (.+) not found in type`)

// Decode parses one or more documents separated by "---". JSON input is
// accepted as well (JSON is valid YAML). Unknown fields are reported as
// warnings and ignored (D27). An error is returned only when the stream itself
// is not readable. HTTP handlers separately require exactly one document
// (P1 Decision 9); this decoder does not impose that request-level limit.
func Decode(data []byte) ([]Decoded, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var out []Decoded
	for {
		var d Decoded
		err := dec.Decode(&d.Doc)
		if errors.Is(err, io.EOF) {
			break
		}
		var typeErr *yaml.TypeError
		switch {
		case errors.As(err, &typeErr):
			for _, msg := range typeErr.Errors {
				if m := unknownFieldMsg.FindStringSubmatch(msg); m != nil {
					d.Warnings = append(d.Warnings, Issue{Code: WarnUnknownField, Path: "line " + m[1],
						Message: fmt.Sprintf("field %s (line %s) is not recognised and was ignored", m[2], m[1])})
				} else {
					d.Errors = append(d.Errors, Issue{Code: ErrParse, Message: msg})
				}
			}
		case err != nil:
			return nil, fmt.Errorf("invalid YAML: %w", err)
		}
		if isEmpty(d.Doc) && len(d.Errors) == 0 && len(d.Warnings) == 0 {
			continue // empty document, e.g. a trailing "---"
		}
		if d.Doc.Kind != KindTopology {
			// Another resource kind: its fields are not ours to report.
			d.Warnings = nil
			d.Errors = append(d.Errors, Issue{Code: ErrKind, Path: "kind", Message: fmt.Sprintf("unsupported kind %q (only %s is supported)", d.Doc.Kind, KindTopology)})
		}
		if d.Doc.SchemaVersion != SchemaVersion {
			d.Errors = append(d.Errors, Issue{Code: ErrSchemaVersion, Path: "schemaVersion", Message: fmt.Sprintf("schemaVersion must be %d", SchemaVersion)})
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil, errors.New("no document found")
	}
	return out, nil
}

// EncodeYAML renders a document as YAML (2-space indent).
func EncodeYAML(doc Document) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func isEmpty(d Document) bool {
	return d.SchemaVersion == 0 && d.Kind == "" && d.Name == "" && d.Description == "" &&
		d.TransportMode == "" && len(d.Stages) == 0
}
