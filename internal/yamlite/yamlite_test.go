package yamlite

import (
	"reflect"
	"testing"
)

const doc = `
# scenario
name: rush_hour   # trailing comment
seed: 42
enabled: true
label: "a # not a comment"
city:
  bbox: [78.95, 21.05, 79.20, 21.25]
  name: Nagpur
hotspots:
  - name: Sitabuldi
    lat: 21.1458
    weight: 3
  - name: 'Railway Station'
    lat: 21.152
list_of_scalars:
  - 1
  - two
empty:
events: []
mix:
  2W: 0.5
  3W: 0.5
`

func TestParse(t *testing.T) {
	v, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if m["name"] != "rush_hour" || m["seed"] != 42.0 || m["enabled"] != true || m["label"] != "a # not a comment" {
		t.Fatalf("scalars %+v", m)
	}
	city := m["city"].(map[string]any)
	if !reflect.DeepEqual(city["bbox"], []any{78.95, 21.05, 79.20, 21.25}) {
		t.Fatalf("bbox %v", city["bbox"])
	}
	hs := m["hotspots"].([]any)
	if len(hs) != 2 || hs[1].(map[string]any)["name"] != "Railway Station" || hs[0].(map[string]any)["weight"] != 3.0 {
		t.Fatalf("hotspots %+v", hs)
	}
	if !reflect.DeepEqual(m["list_of_scalars"], []any{1.0, "two"}) || m["empty"] != nil {
		t.Fatalf("lists %+v", m)
	}
	if m["mix"].(map[string]any)["2W"] != 0.5 {
		t.Fatal("mix")
	}
}

func TestUnmarshalStruct(t *testing.T) {
	var s struct {
		Name     string `json:"name"`
		Seed     int64  `json:"seed"`
		Hotspots []struct {
			Name string  `json:"name"`
			Lat  float64 `json:"lat"`
		} `json:"hotspots"`
		Mix map[string]float64 `json:"mix"`
	}
	if err := Unmarshal([]byte(doc), &s); err != nil {
		t.Fatal(err)
	}
	if s.Seed != 42 || len(s.Hotspots) != 2 || s.Hotspots[0].Lat != 21.1458 || s.Mix["3W"] != 0.5 {
		t.Fatalf("%+v", s)
	}
}

func TestErrors(t *testing.T) {
	for _, bad := range []string{"a: 1\n   b: 2\n", "a: {x: 1}\n", "a: [1, 2\n", "just a line\n", "a: 1\na: 2\n"} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}
