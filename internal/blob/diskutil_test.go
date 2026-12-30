package blob

import "testing"

func TestDiskutilRotates(t *testing.T) {
	plist := func(s string) string {
		return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>BusProtocol</key>
	<string>USB</string>
` + s + `	<key>SystemImage</key>
	<false/>
</dict>
</plist>
`
	}
	for _, c := range []struct {
		what, plist   string
		want, unknown bool
	}{
		{"an SSD", plist("	<key>SolidState</key>\n	<true/>\n"), false, false},
		{"an HDD", plist("	<key>SolidState</key>\n	<false/>\n"), true, false},
		{"a disk that does not say", plist(""), false, true},
		{"nothing", "", false, true},
	} {
		got, err := diskutilRotates([]byte(c.plist))
		if got != c.want || (err != nil) != c.unknown {
			t.Errorf("%s: %v, %v", c.what, got, err)
		}
	}
}
