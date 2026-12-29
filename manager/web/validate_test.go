package webassets

import (
	"testing"
	"testing/fstest"
)

func TestValidateBundle(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files fstest.MapFS
		valid bool
	}{
		{"placeholder", fstest.MapFS{"embed-placeholder.txt": {Data: []byte("placeholder")}}, false},
		{"empty index", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}, false},
		{"missing entry", fstest.MapFS{"index.html": {Data: []byte(`<div id="root"></div><script src="/assets/main.js"></script>`)}}, false},
		{"missing style", fstest.MapFS{"index.html": {Data: []byte(`<div id="root"></div><script src="/assets/main.js"></script><link href="/assets/main.css">`)}, "assets/main.js": {Data: []byte("app()")}}, false},
		{"missing icon", fstest.MapFS{"index.html": {Data: []byte(`<link rel="icon" href="/rcd.svg" /><div id="root"></div><script src="/assets/main.js"></script>`)}, "assets/main.js": {Data: []byte("app()")}}, false},
		{"empty icon", fstest.MapFS{"index.html": {Data: []byte(`<link rel="icon" href="/rcd.svg" /><div id="root"></div><script src="/assets/main.js"></script>`)}, "assets/main.js": {Data: []byte("app()")}, "rcd.svg": {Data: []byte{}}}, false},
		{"complete with icon", fstest.MapFS{"index.html": {Data: []byte(`<link rel="icon" href="/rcd.svg" /><div id="root"></div><script src="/assets/main.js"></script>`)}, "assets/main.js": {Data: []byte("app()")}, "rcd.svg": {Data: []byte("<svg/>")}}, true},
		{"complete", fstest.MapFS{"index.html": {Data: []byte(`<div id="root"></div><script src="/assets/main.js"></script>`)}, "assets/main.js": {Data: []byte("app()")}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateBundle(tc.files); (err == nil) != tc.valid {
				t.Fatalf("valid=%t, error=%v", tc.valid, err)
			}
		})
	}
}
