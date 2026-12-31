package microsoft

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// maxPages and maxEntries bound one list that comes in pages of up to 200 entries.
const (
	maxPages   = 100
	maxEntries = 20000
)

// pageCount counts what one list has read so far. A list that goes on past the limits is an
// error, never a shorter list: a calendar read in part would offer times that are taken.
type pageCount struct{ pages, entries int }

func (n *pageCount) add(entries int) error {
	n.pages++
	n.entries += entries
	if n.pages > maxPages || n.entries > maxEntries {
		return fmt.Errorf("microsoft: the list does not end (%d pages, %d entries read)", n.pages, n.entries)
	}
	return nil
}

// validateGraphURL keeps a request that carries a user's token on the Graph API itself.
// The address of the next page comes out of a reply, so it is checked before it is used.
func (c *Client) validateGraphURL(target *url.URL) error {
	base, err := url.Parse(c.apiBase)
	if err != nil {
		return errors.New("microsoft: the Graph API address is not valid")
	}
	if target.Scheme != base.Scheme || target.Hostname() != base.Hostname() || port(target) != port(base) {
		return errors.New("microsoft: the address is not on the Graph API")
	}
	return nil
}

// port returns the port of u, with https's own port written out.
func port(u *url.URL) string {
	if p := u.Port(); p != "" || u.Scheme != "https" {
		return p
	}
	return "443"
}

// checkGraphRedirect applies the same rule to a redirect. The OAuth transport adds the
// token to every hop, so net/http's own rule for another host does not cover it.
func (c *Client) checkGraphRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("microsoft: stopped after 10 redirects")
	}
	return c.validateGraphURL(req.URL)
}
