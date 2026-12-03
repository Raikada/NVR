package labels

import (
	"testing"
)

func TestTheTable(t *testing.T) {
	all := All()
	if len(all) != 80 {
		t.Fatalf("labels: %d, want 80", len(all))
	}
	seen := map[string]bool{}
	type row struct {
		kind   string
		raises bool
	}
	counts := map[row]int{}
	for _, i := range all {
		if seen[i.Label] {
			t.Errorf("%q is in the table twice", i.Label)
		}
		seen[i.Label] = true
		counts[row{i.Kind, i.Raises}]++
		if i.Name != Name(i.Label) || i.Name == "" {
			t.Errorf("%q: name %q, Name gives %q", i.Label, i.Name, Name(i.Label))
		}
		got, ok := Of(i.Label)
		if !ok || got != i {
			t.Errorf("Of(%q) = %+v, %v", i.Label, got, ok)
		}
		if KindOf(i.Label) != i.Kind || Raises(i.Label) != i.Raises {
			t.Errorf("%q: KindOf %q, Raises %v", i.Label, KindOf(i.Label), Raises(i.Label))
		}
	}
	want := map[row]int{
		{KindPerson, true}:  1,
		{KindVehicle, true}: 8,
		{KindAnimal, true}:  10,
		{KindObject, true}:  5,
		{KindObject, false}: 56,
	}
	if len(counts) != len(want) {
		t.Errorf("rows of the table: %v", counts)
	}
	for r, n := range want {
		if counts[r] != n {
			t.Errorf("%s raises=%v: %d labels, want %d", r.kind, r.raises, counts[r], n)
		}
	}
}

func TestWhichLabelsRaise(t *testing.T) {
	groups := map[string][]string{
		KindPerson:  {"person"},
		KindVehicle: {"bicycle", "car", "motorcycle", "airplane", "bus", "train", "truck", "boat"},
		KindAnimal:  {"bird", "cat", "dog", "horse", "sheep", "cow", "elephant", "bear", "zebra", "giraffe"},
		KindObject:  {"backpack", "handbag", "suitcase", "knife", "baseball bat"},
	}
	raising := map[string]string{}
	for kind, ls := range groups {
		for _, l := range ls {
			raising[l] = kind
		}
	}
	for _, i := range All() {
		kind, raises := raising[i.Label]
		if i.Raises != raises {
			t.Errorf("%q raises: %v, want %v", i.Label, i.Raises, raises)
		}
		if raises && i.Kind != kind {
			t.Errorf("%q: kind %q, want %q", i.Label, i.Kind, kind)
		}
		if !raises && i.Kind != KindObject {
			t.Errorf("%q is noted only, so its kind is object, not %q", i.Label, i.Kind)
		}
	}
	for _, l := range []string{"chair", "potted plant", "laptop", "cup", "tv", "bench", "umbrella"} {
		if Raises(l) {
			t.Errorf("%q must not raise an event", l)
		}
	}
}

func TestFamily(t *testing.T) {
	if Family("car") != Family("truck") || Family("car") != KindVehicle {
		t.Errorf("car %q, truck %q", Family("car"), Family("truck"))
	}
	if Family("dog") != Family("cat") || Family("person") != KindPerson {
		t.Errorf("dog %q, cat %q, person %q", Family("dog"), Family("cat"), Family("person"))
	}
	if Family("cup") == Family("bowl") {
		t.Errorf("a cup and a bowl are one family: %q", Family("cup"))
	}
	if Family("cup") != "object:cup" || Family("knife") == Family("backpack") {
		t.Errorf("cup %q, knife %q, backpack %q", Family("cup"), Family("knife"), Family("backpack"))
	}
	if Family("unicorn") != "" {
		t.Errorf("unknown label: %q", Family("unicorn"))
	}
}

func TestName(t *testing.T) {
	for label, want := range map[string]string{
		"tv":           "TV",
		"cell phone":   "Phone",
		"hair drier":   "Hair dryer",
		"sports ball":  "Ball",
		"potted plant": "Potted plant",
		"person":       "Person",
		"baseball bat": "Baseball bat",
		"unicorn":      "Unicorn",
		"":             "",
	} {
		if got := Name(label); got != want {
			t.Errorf("Name(%q) = %q, want %q", label, got, want)
		}
	}
}

func TestUnknownLabel(t *testing.T) {
	if _, ok := Of("unicorn"); ok {
		t.Error("Of knows a unicorn")
	}
	if KindOf("unicorn") != "" || Raises("unicorn") {
		t.Errorf("unknown label: kind %q, raises %v", KindOf("unicorn"), Raises("unicorn"))
	}
	all := All()
	all[0].Label = "changed"
	if All()[0].Label != "person" {
		t.Error("All hands out the table itself")
	}
}
