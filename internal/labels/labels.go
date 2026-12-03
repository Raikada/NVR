// Package labels is the single definition of what the detector's words
// mean to the recorder: which kind of thing a label is, whether one
// appearing or starting to move raises an event, and what to call it in
// front of a person. The list is fixed in code; there is no setting.
//
// An event is for what a guard would turn his head for. Something alive
// or driving always is. Of things, only what is brought in or left
// behind (a backpack, a handbag, a suitcase) and what can hurt (a
// knife, a baseball bat). Everything else is noted only: it is
// followed, and when it is moved it is put on the footage record, but
// it never raises an event.
package labels

import "strings"

// The kinds of thing.
const (
	KindPerson  = "person"
	KindVehicle = "vehicle"
	KindAnimal  = "animal"
	KindObject  = "object" // everything else; the specific label says what
)

// Info is what the recorder knows about one of the detector's labels.
type Info struct {
	Label  string // the model's word: "potted plant"
	Kind   string // person | vehicle | animal | object
	Raises bool   // a new or newly moving one raises an event
	Name   string // plain words for a person: "Potted plant"
}

// names are the labels whose plain name is not just the label with a
// capital first letter.
var names = map[string]string{
	"tv":          "TV",
	"cell phone":  "Phone",
	"hair drier":  "Hair dryer",
	"sports ball": "Ball",
}

func entry(label, kind string, raises bool) Info {
	return Info{Label: label, Kind: kind, Raises: raises, Name: Name(label)}
}

func person(l string) Info  { return entry(l, KindPerson, true) }
func vehicle(l string) Info { return entry(l, KindVehicle, true) }
func animal(l string) Info  { return entry(l, KindAnimal, true) }
func thing(l string) Info   { return entry(l, KindObject, true) }
func noted(l string) Info   { return entry(l, KindObject, false) }

// table is the 80 classes of the COCO data set in the model's order,
// index 0 to 79.
var table = []Info{
	person("person"),
	vehicle("bicycle"), vehicle("car"), vehicle("motorcycle"), vehicle("airplane"),
	vehicle("bus"), vehicle("train"), vehicle("truck"), vehicle("boat"),
	noted("traffic light"), noted("fire hydrant"), noted("stop sign"), noted("parking meter"),
	noted("bench"),
	animal("bird"), animal("cat"), animal("dog"), animal("horse"), animal("sheep"),
	animal("cow"), animal("elephant"), animal("bear"), animal("zebra"), animal("giraffe"),
	thing("backpack"), noted("umbrella"), thing("handbag"), noted("tie"), thing("suitcase"),
	noted("frisbee"), noted("skis"), noted("snowboard"), noted("sports ball"), noted("kite"),
	thing("baseball bat"), noted("baseball glove"), noted("skateboard"), noted("surfboard"),
	noted("tennis racket"), noted("bottle"), noted("wine glass"), noted("cup"), noted("fork"),
	thing("knife"), noted("spoon"), noted("bowl"), noted("banana"), noted("apple"),
	noted("sandwich"), noted("orange"), noted("broccoli"), noted("carrot"), noted("hot dog"),
	noted("pizza"), noted("donut"), noted("cake"), noted("chair"), noted("couch"),
	noted("potted plant"), noted("bed"), noted("dining table"), noted("toilet"), noted("tv"),
	noted("laptop"), noted("mouse"), noted("remote"), noted("keyboard"), noted("cell phone"),
	noted("microwave"), noted("oven"), noted("toaster"), noted("sink"), noted("refrigerator"),
	noted("book"), noted("clock"), noted("vase"), noted("scissors"), noted("teddy bear"),
	noted("hair drier"), noted("toothbrush"),
}

var byLabel = func() map[string]Info {
	m := make(map[string]Info, len(table))
	for _, i := range table {
		m[i.Label] = i
	}
	return m
}()

// All returns the 80 labels in the model's order (COCO index 0 to 79).
// The slice is the caller's own.
func All() []Info {
	return append([]Info(nil), table...)
}

// Of returns what is known about a label.
func Of(label string) (Info, bool) {
	i, ok := byLabel[label]
	return i, ok
}

// KindOf returns the kind of a label, or "" for a label the table does
// not have.
func KindOf(label string) string { return byLabel[label].Kind }

// Raises reports whether a new or newly moving thing with this label
// raises an event. It is false for a label the table does not have.
func Raises(label string) bool { return byLabel[label].Raises }

// Name is the label in plain words: first letter capital, with these
// four exceptions: tv -> "TV", cell phone -> "Phone", hair drier ->
// "Hair dryer", sports ball -> "Ball". An unknown label is returned
// with its first letter capital.
func Name(label string) string {
	if n, ok := names[label]; ok {
		return n
	}
	if label == "" {
		return ""
	}
	return strings.ToUpper(label[:1]) + label[1:]
}

// Family is what counts as the same sort of thing while following it
// from picture to picture: the kind for a person, vehicle or animal
// ("vehicle": a pickup the model calls car in one picture and truck in
// the next is one thing), and "object:"+label for an object (a cup is
// never a bowl). It is "" for a label the table does not have.
func Family(label string) string {
	i, ok := byLabel[label]
	switch {
	case !ok:
		return ""
	case i.Kind == KindObject:
		return KindObject + ":" + label
	}
	return i.Kind
}
