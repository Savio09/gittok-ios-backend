package preview

import (
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/crawler"
)

func TestPurposeAndExampleUseRealProjectText(t *testing.T) {
	for _, tc := range []struct{ file, body, purpose, example, lines string }{
		{"README.rst", "Run tasks periodically.\n\n.. code-block:: python\n\n    import schedule\n    import time\n\n    def job():\n        print('hello')\n\n    schedule.every(10).seconds.do(job)\n    schedule.every(12).hours.do(job)\n\n", "Run tasks periodically.", "    import schedule\n    import time\n\n    def job():\n        print('hello')\n\n    schedule.every(10).seconds.do(job)", "5-11"},
		{"README.md", "Send events to receivers.\n\n~~~pycon\n>>> from events import signal\n>>> event = signal('start')\n>>> event.connect(listener)\n\n>>> event.send(1)\nRound 1\n~~~\n", "Send events to receivers.", ">>> event.send(1)\nRound 1", "8-9"},
		{"README.md", "# Tidy\n\n> Slugify a string\n\nUseful for URLs, filenames and IDs.\n\n~~~js\nslugify('A B');\n//=> 'a-b'\n~~~\n", "> Slugify a string\n\nUseful for URLs, filenames and IDs.", "slugify('A B');\n//=> 'a-b'", "8-9"},
		{"README.go.md", "# Web\n\nStart a web server.\n\n~~~go\npackage main\n\nimport (\n \"log\"\n \"net/http\"\n)\n\nfunc main() {\n server := simple.New()\n server.Start()\n}\n~~~\n", "Start a web server.", " server := simple.New()\n server.Start()\n}", "14-16"},
		{"README.rst", ".. image:: https://example.org/build.svg\n    :target: https://example.org\n\nProject\n=======\n\nMakes text visible in color\non Windows.\n\nUsage\n-----\n\n.. code-block:: bash\n\n    pip install example\n\n.. code-block:: python\n\n    from paint import red\n    print(red('hi'))\n\nThanks!\n", "Makes text visible in color\non Windows.", "    from paint import red\n    print(red('hi'))", "19-20"},
		{"README.md", "# Tool\n\n[![CI](ci.svg)](build)\n\nConvert words into URL slugs.\n\n## Install\n\n~~~shell\nnpm install tiny\n~~~\n\n## Usage\n\n~~~js\nslugify('Hi you')\n//=> 'hi-you'\n~~~\n", "Convert words into URL slugs.", "slugify('Hi you')\n//=> 'hi-you'", "16-17"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			in := inputForTest()
			in.Inspection = crawler.InspectionFromSources("", []string{tc.file}, map[string]string{tc.file: tc.body})
			in.Inspection.Revision = crawler.Revision{Ref: testSHA, Resolved: true}
			purpose, example := false, false
			for _, c := range claimsIn(Build(in)) {
				if c.Label == "README passage" {
					purpose = c.Excerpt == tc.purpose
				}
				if c.Label == "Usage example" {
					example = c.Excerpt == tc.example && c.Source.Lines == tc.lines && strings.Contains(c.Source.URL, testSHA)
					if err := ValidateClaim(in, c); err != nil {
						t.Fatal(err)
					}
					c.Excerpt += " invented"
					if ValidateClaim(in, c) == nil {
						t.Fatal("accepted a fabricated example")
					}
				}
			}
			if !purpose || !example {
				t.Fatalf("purpose=%v example=%v, got %+v", purpose, example, claimsIn(Build(in)))
			}
		})
	}
}
func TestPreviewDeclinesAnUnsubstantiatedExample(t *testing.T) {
	for _, body := range []string{"Tool\n====\n\n.. image:: ci.png\n", "## Usage\n~~~sh\nnpm install tool\n~~~", "### Usage\n~~~py\nprint('unfinished')", "<!--\n~~~js\nalert(1)\n~~~\n-->", "## Usage\n~~~js\n" + strings.Repeat("x", 1500) + "()\n~~~"} {
		in := inputForTest()
		in.Inspection = crawler.InspectionFromSources("", []string{"README.md"}, map[string]string{"README.md": body})
		in.Inspection.Revision = crawler.Revision{Ref: testSHA, Resolved: true}
		for _, c := range claimsIn(Build(in)) {
			if c.Label == "Usage example" || c.Excerpt == "Tool\n====" {
				t.Fatalf("not a usable example: %+v", c)
			}
		}
	}
}
