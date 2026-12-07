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

package validation

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	in := Report{
		Loaded: 1,
		Quarantined: []Quarantined{
			{MountName: "a", Reason: "name_collision", Detail: `frontmatter.name "x" is declared by mounts: a, b`},
			{MountName: "b", Reason: "name_collision", Detail: `frontmatter.name "x" is declared by mounts: a, b`},
		},
	}
	b, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Decode(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if out.V != Version || out.Loaded != 1 || out.QuarantinedCount != 2 || len(out.Quarantined) != 2 {
		t.Fatalf("round trip = %+v", out)
	}
	if out.Quarantined[1] != in.Quarantined[1] {
		t.Fatalf("entry = %+v, want %+v", out.Quarantined[1], in.Quarantined[1])
	}
}

func TestEncodeTruncatesToLimit(t *testing.T) {
	var qs []Quarantined
	for i := range 100 {
		qs = append(qs, Quarantined{
			MountName: fmt.Sprintf("mount-%03d", i),
			Reason:    "invalid_skill",
			Detail:    strings.Repeat("é", 2000),
		})
	}
	b, err := Encode(Report{Quarantined: qs, Error: strings.Repeat("x", 5000)})
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > MaxEncodedBytes {
		t.Fatalf("encoded %d bytes, want <= %d", len(b), MaxEncodedBytes)
	}
	out, err := Decode(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if out.QuarantinedCount != 100 {
		t.Fatalf("QuarantinedCount = %d, want 100", out.QuarantinedCount)
	}
	if len(out.Quarantined) == 0 || len(out.Quarantined) >= 100 {
		t.Fatalf("kept %d entries, want a truncated non-empty prefix", len(out.Quarantined))
	}
	for _, q := range out.Quarantined {
		if len(q.Detail) > MaxDetailBytes || !utf8.ValidString(q.Detail) || !strings.HasSuffix(q.Detail, "…") {
			t.Fatalf("detail not truncated cleanly: %d bytes", len(q.Detail))
		}
	}
	if len(out.Error) > MaxErrorBytes {
		t.Fatalf("error %d bytes, want <= %d", len(out.Error), MaxErrorBytes)
	}
}

func TestDecodeRejectsInvalid(t *testing.T) {
	for _, in := range []string{"", "not json", `{"v":2}`} {
		if _, err := Decode(in); err == nil {
			t.Errorf("Decode(%q) succeeded, want error", in)
		}
	}
}

func TestEncodeKeepsLoadedSkills(t *testing.T) {
	in := Report{Skills: []Loaded{{MountName: "sql-review", Name: "sql-review"}}}
	b, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Decode(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if out.Loaded != 1 || len(out.Skills) != 1 || out.Skills[0] != in.Skills[0] {
		t.Fatalf("round trip = %+v", out)
	}

	var many []Loaded
	for i := range 500 {
		many = append(many, Loaded{MountName: fmt.Sprintf("mount-%03d", i), Name: fmt.Sprintf("skill-%03d", i)})
	}
	b, err = Encode(Report{Skills: many, Quarantined: []Quarantined{{MountName: "bad", Reason: "invalid_skill"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > MaxEncodedBytes {
		t.Fatalf("encoded %d bytes", len(b))
	}
	out, err = Decode(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if out.Loaded != 500 || out.QuarantinedCount != 1 || len(out.Quarantined) != 0 || len(out.Skills) == 0 || len(out.Skills) >= 500 {
		t.Fatalf("truncation kept skills=%d quarantined=%d loaded=%d", len(out.Skills), len(out.Quarantined), out.Loaded)
	}
}
