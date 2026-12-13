package main

import (
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// Substack-style markup nests block elements inside headings and links and
// adds htmx/ARIA attributes; all of it must be gone before the XHTML is valid.
func TestSanitizeNesting(t *testing.T) {
	src := `<body>
<h2>Section<div class="anchor" aria-valuenow="1" hx-boost="true"></div></h2>
<center><figure><img src="a.jpg" height="1.5em" width="200"></figure></center>
<p>text</p>
</body>`

	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	body := findElement(doc, "body")
	stripElements(body)
	sanitizeNesting(body)
	out, err := renderChildren(body)
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"<div", "<center", "aria-", "hx-", "height="} {
		if strings.Contains(out, bad) {
			t.Errorf("output still contains %q: %s", bad, out)
		}
	}
	for _, want := range []string{"Section", "<figure>", `src="a.jpg"`, `width="200"`, "text"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lost %q: %s", want, out)
		}
	}
}
