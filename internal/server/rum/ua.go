package rum

import "strings"

// agent is a User-Agent reduced to a few low-cardinality families. The raw
// header is never stored.
type agent struct {
	Browser string // Chrome, Edge, Firefox, Safari, Opera, Samsung Internet, IE, Other
	Version string // major version, "" if unknown
	OS      string // Windows, macOS, iOS, Android, ChromeOS, Linux, Other
	Device  string // desktop, mobile, tablet
}

var browsers = []struct{ token, name string }{
	// Order matters: Edge, Opera and Samsung also contain "Chrome/".
	{"Edg/", "Edge"},
	{"EdgA/", "Edge"},
	{"EdgiOS/", "Edge"},
	{"OPR/", "Opera"},
	{"SamsungBrowser/", "Samsung Internet"},
	{"Firefox/", "Firefox"},
	{"FxiOS/", "Firefox"},
	{"CriOS/", "Chrome"},
	{"Chrome/", "Chrome"},
	{"Version/", "Safari"}, // Safari puts its version after Version/
	{"MSIE ", "IE"},
	{"Trident/", "IE"},
}

func parseUA(ua string) agent {
	if len(ua) > 512 {
		ua = ua[:512]
	}
	a := agent{Browser: "Other", OS: "Other", Device: "desktop"}
	for _, b := range browsers {
		i := strings.Index(ua, b.token)
		if i < 0 {
			continue
		}
		if b.name == "Safari" && !strings.Contains(ua, "Safari/") {
			continue
		}
		a.Browser = b.name
		if b.token != "Trident/" {
			a.Version = major(ua[i+len(b.token):])
		}
		break
	}
	switch {
	case strings.Contains(ua, "Windows"):
		a.OS = "Windows"
	case strings.Contains(ua, "Android"):
		a.OS = "Android"
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPad"), strings.Contains(ua, "iPod"):
		a.OS = "iOS"
	case strings.Contains(ua, "CrOS"):
		a.OS = "ChromeOS"
	case strings.Contains(ua, "Mac OS X"), strings.Contains(ua, "Macintosh"):
		a.OS = "macOS"
	case strings.Contains(ua, "Linux"):
		a.OS = "Linux"
	}
	switch {
	case strings.Contains(ua, "iPad"), strings.Contains(ua, "Tablet"),
		a.OS == "Android" && !strings.Contains(ua, "Mobile"):
		a.Device = "tablet"
	case strings.Contains(ua, "Mobi"), strings.Contains(ua, "iPhone"):
		a.Device = "mobile"
	}
	return a
}

// major returns the leading digits of s (at most 4).
func major(s string) string {
	n := 0
	for n < len(s) && n < 4 && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return s[:n]
}
