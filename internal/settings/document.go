// Package settings separates persisted documents from effective configuration
// and public views. Documents must never be returned from a management API.
package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// Document retains unknown fields and exact JSON numbers during partial writes.
type Document map[string]any

func Parse(raw []byte) (Document, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc Document
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, errors.New("config must be a JSON object")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("config must contain exactly one JSON object")
	}
	return doc, nil
}

func (d Document) Bytes() ([]byte, error) {
	raw, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func (d Document) Section(key string) map[string]any {
	section, _ := d[key].(map[string]any)
	if section == nil {
		section = map[string]any{}
		d[key] = section
	}
	return section
}
