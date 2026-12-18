//go:build go1.27

package platformhttp

import "crypto/tls"

var curvePreferences = []tls.CurveID{tls.MLKEM1024, tls.CurveP384, tls.CurveP256}
