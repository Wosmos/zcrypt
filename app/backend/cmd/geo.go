package cmd

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zcrypt/zcrypt/types"
)

// HandleGeoCountry reports the visitor's country (see visitorLocation). The
// client only uses it to suggest a language, so a spoofed header costs
// nothing; the IP itself is never logged or returned.
// GET /api/geo/country
func (s *Server) HandleGeoCountry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_ = json.NewEncoder(w).Encode(map[string]string{"country": s.visitorLocation(r).Country})
}

// visitorLocation places the person behind a request: the edge's own
// location headers when it sent them, otherwise a lookup of their address in
// the local database. A request relayed by the site's Worker (the desktop and
// Android apps, /dl installers) reaches us from the Worker's address, so the
// location and address it names for the person are used instead.
func (s *Server) visitorLocation(r *http.Request) types.GeoLocation {
	if s.viaOwnProxy(r) {
		if loc := proxiedLocation(r); loc.Country != "" {
			return loc
		}
	}
	if loc := edgeLocation(r); loc.Country != "" {
		return loc
	}
	ip := s.clientIP(r)
	if fwd := s.proxiedVisitorIP(r); fwd != "" {
		ip = fwd
	}
	p := s.geo.Lookup(ip)
	return types.GeoLocation{
		Country: p.Country,
		Region:  cleanGeoText(p.Region, maxRegionRunes),
		City:    cleanGeoText(p.City, maxCityRunes),
	}
}

func firstForwarded(v string) string {
	first, _, _ := strings.Cut(v, ",")
	if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
		return ip.String()
	}
	return ""
}

// visitorCountry is the country Cloudflare attached to a direct request.
func visitorCountry(r *http.Request) string {
	if c := strings.ToUpper(strings.TrimSpace(r.Header.Get("CF-IPCountry"))); isCountryCode(c) {
		return c
	}
	return ""
}

const (
	maxRegionRunes = 48
	maxCityRunes   = 64
)

// edgeLocation reports the country, region and city the edge attached to
// the request. Cloudflare sends region and city only with its
// visitor-location transform enabled. Region and city are free text from
// a header, so they are decoded, stripped of control characters and capped
// before anything stores them.
func edgeLocation(r *http.Request) types.GeoLocation {
	return types.GeoLocation{
		Country: visitorCountry(r),
		Region:  geoHeader(r, maxRegionRunes, "CF-Region-Code", "CF-Region"),
		City:    geoHeader(r, maxCityRunes, "CF-IPCity"),
	}
}

// proxiedLocation is the location the site's Cloudflare Worker copied from
// Cloudflare's headers for the person; the caller checks the proxy secret.
func proxiedLocation(r *http.Request) types.GeoLocation {
	c := strings.ToUpper(strings.TrimSpace(r.Header.Get(hdrVisitorCountry)))
	if !isCountryCode(c) {
		return types.GeoLocation{}
	}
	return types.GeoLocation{
		Country: c,
		Region:  geoHeader(r, maxRegionRunes, hdrVisitorRegion),
		City:    geoHeader(r, maxCityRunes, hdrVisitorCity),
	}
}

func geoHeader(r *http.Request, limit int, names ...string) string {
	for _, h := range names {
		if v := cleanGeoText(r.Header.Get(h), limit); v != "" {
			return v
		}
	}
	return ""
}

func cleanGeoText(v string, limit int) string {
	if dec, err := url.PathUnescape(v); err == nil {
		v = dec
	}
	if !utf8.ValidString(v) {
		return ""
	}
	v = strings.Map(func(c rune) rune {
		if unicode.IsSpace(c) {
			return ' '
		}
		if unicode.IsControl(c) || c == unicode.ReplacementChar {
			return -1
		}
		return c
	}, v)
	v = strings.Join(strings.Fields(v), " ")
	if utf8.RuneCountInString(v) > limit {
		v = strings.TrimSpace(string([]rune(v)[:limit]))
	}
	return v
}

// isCountryCode reports whether c is an upper-case two-letter code that names
// a real place (not Cloudflare's XX unknown or T1 Tor markers).
func isCountryCode(c string) bool {
	return len(c) == 2 && c[0] >= 'A' && c[0] <= 'Z' && c[1] >= 'A' && c[1] <= 'Z' && c != "XX" && c != "T1"
}

// deviceLabel is describeUserAgent for a stored agent, empty when none was
// recorded.
// lastDevice names the app a user last signed in with, from the client marker
// when that session sent one, else from the browser's user agent.
func lastDevice(client, ua string) string {
	if l := clientLabel(client); l != "" {
		return l
	}
	return deviceLabel(ua)
}

func deviceLabel(ua string) string {
	if ua == "" {
		return ""
	}
	return describeUserAgent(ua)
}
