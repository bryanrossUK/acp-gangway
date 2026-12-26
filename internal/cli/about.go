package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/bryanrossuk/acp-gangway/internal/about"
	"github.com/bryanrossuk/acp-gangway/internal/ui"
)

// cmdAbout says what acp-gangway is and where it lives, and lists the
// third-party code built into it. --licences prints their notices in full,
// which is how the binary carries them wherever it's copied.
func cmdAbout(args []string, io IO) error {
	fs := newFlags("about", io)
	var full bool
	fs.BoolVar(&full, "licences", false, "print the copyright notices and licences of the third-party code built in")
	fs.BoolVar(&full, "licenses", false, "same as --licences")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: acp-gangway about [--licences]")
	}
	notices := about.Notices()
	if full {
		// Plain text in a terminal too: this is for reading and copying.
		for i, n := range notices {
			if i > 0 {
				fmt.Fprintln(io.Stdout)
			}
			fmt.Fprintf(io.Stdout, "%s\n%s\n\n%s", noticeHeading(n), strings.Repeat("=", len(noticeHeading(n))), n.Text)
		}
		return nil
	}

	out := ui.New(io.Stdout)
	out.Title("acp-gangway %s", Version)
	out.Line("%s", about.Description)
	out.Blank()
	out.Fields(
		ui.Field{Label: "Project", Value: about.Project},
		ui.Field{Label: "Licence", Value: about.Licence},
	)
	out.Blank()
	out.Line("Includes third-party code:")
	tw := tabwriter.NewWriter(io.Stdout, 0, 0, 2, ' ', 0)
	for _, n := range notices {
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", n.Name, n.Version, n.Licence)
	}
	tw.Flush()
	out.Blank()
	out.Line("Their copyright notices and licences:")
	out.Cmd("acp-gangway about --licences")
	return nil
}

func noticeHeading(n about.Notice) string {
	h := n.Name
	if n.Version != "" {
		h += " " + n.Version
	}
	return h + " (" + n.Licence + ")"
}
