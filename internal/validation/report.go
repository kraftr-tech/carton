/*
Copyright 2026 Kraftr.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package validation defines the compact skill validation report that
// "carton-server validate" writes to its termination message in a
// carton-operator validation Job, and that the operator reads back from the
// Pod status to record a Skill version's validation outcome.
package validation

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

const (
	// Version is the report schema version.
	Version = 1

	// MaxEncodedBytes bounds the encoded report to the kubelet's per-container
	// termination message limit.
	MaxEncodedBytes = 4096

	// MaxDetailBytes bounds a single quarantine detail before encoding.
	MaxDetailBytes = 512

	// MaxErrorBytes bounds the top-level loader error before encoding.
	MaxErrorBytes = 1024
)

// Quarantined describes one quarantined skill mount.
type Quarantined struct {
	MountName string `json:"mount"`
	Reason    string `json:"reason"`
	Detail    string `json:"detail,omitempty"`
}

// Loaded describes one healthy skill mount.
type Loaded struct {
	MountName string `json:"mount"`
	// Name is the SKILL.md frontmatter.name.
	Name string `json:"name"`
}

// Report is the outcome of validating a skills directory.
type Report struct {
	V int `json:"v"`
	// Loaded is the number of healthy skills.
	Loaded int `json:"loaded"`
	// Skills lists healthy skills sorted by name. It may be shorter than Loaded
	// when the report was truncated to fit MaxEncodedBytes.
	Skills []Loaded `json:"skills,omitempty"`
	// Quarantined lists quarantined mounts sorted by mount name. It may be
	// shorter than QuarantinedCount when the report was truncated to fit
	// MaxEncodedBytes.
	Quarantined []Quarantined `json:"quarantined,omitempty"`
	// QuarantinedCount is the total number of quarantined mounts.
	QuarantinedCount int `json:"quarantinedCount"`
	// Error is set when the skills directory could not be indexed at all.
	Error string `json:"error,omitempty"`
}

// Encode marshals r into at most MaxEncodedBytes bytes, truncating long
// strings and dropping trailing quarantine entries as needed. QuarantinedCount
// is preserved so readers can tell how many entries were dropped.
func Encode(r Report) ([]byte, error) {
	r.V = Version
	if r.QuarantinedCount < len(r.Quarantined) {
		r.QuarantinedCount = len(r.Quarantined)
	}
	r.Error = truncate(r.Error, MaxErrorBytes)
	qs := make([]Quarantined, len(r.Quarantined))
	for i, q := range r.Quarantined {
		q.Detail = truncate(q.Detail, MaxDetailBytes)
		qs[i] = q
	}
	if r.Loaded < len(r.Skills) {
		r.Loaded = len(r.Skills)
	}
	skills := r.Skills
	// Drop trailing quarantine entries first, then trailing loaded skills,
	// until the report fits. Counts keep the totals.
	fits := func(sk []Loaded, q []Quarantined) ([]byte, bool, error) {
		r.Skills, r.Quarantined = sk, q
		b, err := json.Marshal(r)
		return b, err == nil && len(b) <= MaxEncodedBytes, err
	}
	for n := len(qs); n >= 0; n-- {
		if b, ok, err := fits(skills, nonEmpty(qs[:n])); err != nil || ok {
			return b, err
		}
	}
	for n := len(skills) - 1; n >= 0; n-- {
		if b, ok, err := fits(nonEmpty(skills[:n]), nil); err != nil || ok {
			return b, err
		}
	}
	return nil, errors.New("validation report exceeds termination message limit")
}

// nonEmpty returns nil for an empty slice so it is omitted from JSON.
func nonEmpty[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	return s
}

// Decode parses a report written by Encode.
func Decode(data string) (Report, error) {
	var r Report
	if err := json.Unmarshal([]byte(data), &r); err != nil {
		return Report{}, fmt.Errorf("decoding validation report: %w", err)
	}
	if r.V != Version {
		return Report{}, fmt.Errorf("unsupported validation report version %d", r.V)
	}
	if r.QuarantinedCount < len(r.Quarantined) {
		r.QuarantinedCount = len(r.Quarantined)
	}
	if r.Loaded < len(r.Skills) {
		r.Loaded = len(r.Skills)
	}
	return r, nil
}

// truncate shortens s to at most limit bytes on a rune boundary, marking the
// cut with an ellipsis.
func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const ellipsis = "…"
	cut := limit - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}
