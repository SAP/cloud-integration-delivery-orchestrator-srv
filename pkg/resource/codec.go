package resource

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"

	"gopkg.in/yaml.v3"
)

// Common YAML/JSON decode issue codes shared across declarative resources.
const (
	IssueCodeParse         IssueCode = "PARSE_ERROR"
	IssueCodeKind          IssueCode = "UNSUPPORTED_KIND"
	IssueCodeSchemaVersion IssueCode = "UNSUPPORTED_SCHEMA_VERSION"
	IssueCodeUnknownField  IssueCode = "UNKNOWN_FIELD"
)

var (
	// ErrInvalidYAML indicates the byte stream itself could not be parsed as YAML/JSON.
	ErrInvalidYAML = errors.New("invalid YAML")
	// ErrDocumentCountInvalid indicates the stream did not contain exactly one non-empty document.
	ErrDocumentCountInvalid = errors.New("exactly one document is required")
)

// Document is the generic D27 flat YAML/JSON wire envelope shared by
// declarative resources (RFC 032 D27, P7 Decision 2).
// yaml:",inline" flattens Spec fields to top-level for both YAML and JSON
// inputs decoded/encoded via gopkg.in/yaml.v3.
type Document[T any] struct {
	SchemaVersion int    `yaml:"schemaVersion"`
	Kind          string `yaml:"kind"`
	Spec          T      `yaml:",inline"`
}

// NewDocument wraps a domain definition with its D27 header fields.
func NewDocument[T any](schemaVersion int, kind string, spec T) Document[T] {
	return Document[T]{SchemaVersion: schemaVersion, Kind: kind, Spec: spec}
}

// DecodedDocument holds one parsed declarative document alongside strict-mode
// decode errors and unknown-field warnings (RFC 032 D27).
type DecodedDocument[T any] struct {
	Doc      T
	Errors   []Issue
	Warnings []Issue
}

// Matches yaml.v3 strict mode error lines such as:
// "line 7: field tenant not found in type ..."
var unknownFieldMsg = regexp.MustCompile(`^line (\d+): field (.+) not found in type`)

// DecodeSingleYAML parses a single YAML or JSON document in strict mode.
// Unknown fields are reported as warnings and ignored (RFC 032 D27), while
// type errors are recorded in Errors. Returns ErrInvalidYAML when the stream
// itself is malformed and ErrDocumentCountInvalid when the number of non-empty
// documents is not 1.
func DecodeSingleYAML[T any](
	data []byte,
	expectedKind string,
	expectedSchemaVersion int,
	isEmpty func(T) bool,
	header func(T) (kind string, schemaVersion int),
) (DecodedDocument[T], error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var docs []DecodedDocument[T]
	for {
		var d DecodedDocument[T]
		err := dec.Decode(&d.Doc)
		if errors.Is(err, io.EOF) {
			break
		}
		var typeErr *yaml.TypeError
		switch {
		case errors.As(err, &typeErr):
			for _, msg := range typeErr.Errors {
				if m := unknownFieldMsg.FindStringSubmatch(msg); m != nil {
					d.Warnings = append(d.Warnings, Issue{
						Code:    IssueCodeUnknownField,
						Path:    "line " + m[1],
						Message: fmt.Sprintf("field %s (line %s) is not recognised and was ignored", m[2], m[1]),
					})
				} else {
					d.Errors = append(d.Errors, Issue{
						Code:    IssueCodeParse,
						Message: msg,
					})
				}
			}
		case err != nil:
			return DecodedDocument[T]{}, fmt.Errorf("%w: %w", ErrInvalidYAML, err)
		}
		if isEmpty(d.Doc) && len(d.Errors) == 0 && len(d.Warnings) == 0 {
			continue // ignore empty documents (e.g. trailing "---")
		}
		kind, schemaVersion := header(d.Doc)
		if kind != expectedKind {
			d.Warnings = nil
			d.Errors = append(d.Errors, Issue{
				Code:    IssueCodeKind,
				Path:    "kind",
				Message: fmt.Sprintf("unsupported kind %q (only %s is supported)", kind, expectedKind),
			})
		}
		if schemaVersion != expectedSchemaVersion {
			d.Errors = append(d.Errors, Issue{
				Code:    IssueCodeSchemaVersion,
				Path:    "schemaVersion",
				Message: fmt.Sprintf("schemaVersion must be %d", expectedSchemaVersion),
			})
		}
		docs = append(docs, d)
	}

	if len(docs) != 1 {
		return DecodedDocument[T]{}, fmt.Errorf("%w, got %d", ErrDocumentCountInvalid, len(docs))
	}
	return docs[0], nil
}

// EncodeYAML renders a document as 2-space indented YAML.
func EncodeYAML(doc any) ([]byte, error) {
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
