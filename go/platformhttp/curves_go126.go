//go:build !go1.27

package platformhttp

import "crypto/tls"

// Go before 1.27 has no ML-KEM-1024, so it keeps its default key exchanges.
var curvePreferences []tls.CurveID
