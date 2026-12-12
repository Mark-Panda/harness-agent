package memory

import "testing"

func TestParseFactCandidatesCorrectionAlwaysWinsRegardlessOfOrder(t *testing.T) {
	rawA := `{"facts":[
		{"key":"preference.language","value":"Chinese","confidence":0.80,"correction":true},
		{"key":"preference.language","value":"English","confidence":0.95,"correction":false}
	]}`
	rawB := `{"facts":[
		{"key":"preference.language","value":"English","confidence":0.95,"correction":false},
		{"key":"preference.language","value":"Chinese","confidence":0.80,"correction":true}
	]}`

	for name, raw := range map[string]string{"correction-first": rawA, "non-correction-first": rawB} {
		facts, err := ParseFactCandidates(raw, 10, 4096)
		if err != nil {
			t.Fatalf("%s: ParseFactCandidates() error = %v", name, err)
		}
		if len(facts) != 1 || !facts[0].Correction || string(facts[0].Value) != `"Chinese"` {
			t.Fatalf("%s: got %#v, want explicit correction Chinese", name, facts)
		}
	}
}
