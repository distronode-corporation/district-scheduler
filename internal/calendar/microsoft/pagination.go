package microsoft

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const (
	maxGraphPages   = 100
	maxGraphObjects = 20_000
)

// graphPageBudget bounds response-selected pagination work. Object counts are based on
// decoded provider objects, before filtering, so a response cannot evade the limit by
// filling pages with entries the caller later ignores.
type graphPageBudget struct {
	pages   int
	objects int
}

func (b *graphPageBudget) startPage() error {
	if b.pages >= maxGraphPages {
		return fmt.Errorf("microsoft: Graph pagination exceeded %d pages", maxGraphPages)
	}
	b.pages++
	return nil
}

func (b *graphPageBudget) addObjects(n int) error {
	if n > maxGraphObjects-b.objects {
		return fmt.Errorf("microsoft: Graph pagination exceeded %d objects", maxGraphObjects)
	}
	b.objects += n
	return nil
}

// validateGraphURL restricts an authenticated request to the exact configured Graph
// origin. apiBase is fixed to HTTPS outside tests; loopback HTTP is accepted only so the
// package's local httptest servers can exercise the same boundary.
func (c *Client) validateGraphURL(target *url.URL) error {
	base, err := url.Parse(c.apiBase)
	if err != nil || base.Scheme == "" || base.Host == "" || base.User != nil || base.Fragment != "" {
		return fmt.Errorf("microsoft: invalid Graph API base URL")
	}
	if base.Scheme != "https" {
		ip := net.ParseIP(base.Hostname())
		if !strings.EqualFold(base.Hostname(), "localhost") && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("microsoft: Graph API base URL must use HTTPS")
		}
	}
	if target == nil || target.Scheme == "" || target.Host == "" {
		return fmt.Errorf("microsoft: Graph URL must be absolute")
	}
	if target.User != nil {
		return fmt.Errorf("microsoft: Graph URL must not contain userinfo")
	}
	if target.Fragment != "" {
		return fmt.Errorf("microsoft: Graph URL must not contain a fragment")
	}
	if !strings.EqualFold(target.Scheme, base.Scheme) || !strings.EqualFold(target.Host, base.Host) {
		return fmt.Errorf("microsoft: Graph URL is outside the configured origin")
	}
	return nil
}

// checkGraphRedirect runs before net/http sends the redirected request, preventing the
// OAuth transport from attaching a bearer token to a response-selected destination.
func (c *Client) checkGraphRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("microsoft: stopped after 10 Graph redirects")
	}
	if err := c.validateGraphURL(req.URL); err != nil {
		return fmt.Errorf("microsoft: refusing Graph redirect: %w", err)
	}
	return nil
}
