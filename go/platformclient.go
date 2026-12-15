package parallelworks

import (
	"cmp"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/parallelworks/sdk/go/v8/platformhttp"
)

var ErrOffPlatformRedirect = errors.New("stopped after a redirect off the platform's origin, as a captive portal or proxy sends")
var ErrRedirectedAsGet = errors.New("stopped after a redirect that would send a write on as a GET, as a login proxy asks")

// CheckPlatformRedirect keeps the method and origin: a login page isn't the platform's answer to a write.
func CheckPlatformRedirect(req *http.Request, via []*http.Request) error {
	if err := CheckRedirect(req, via); err != nil && !errors.Is(err, http.ErrUseLastResponse) {
		return err
	}
	if !samePlatformOrigin(via[0].URL, req.URL) {
		return ErrOffPlatformRedirect
	}
	if cmp.Or(req.Method, http.MethodGet) != cmp.Or(via[len(via)-1].Method, http.MethodGet) {
		return ErrRedirectedAsGet
	}
	return nil
}

func samePlatformOrigin(from, to *url.URL) bool {
	// Keep pw's host comparison: EqualFold alone also equates names such as s and ſ.
	return sameOrigin(from, to) && (to.User == nil || from.User != nil) &&
		strings.ToLower(from.Hostname()) == strings.ToLower(to.Hostname())
}

// NewPlatformHTTPClient uses pw's trust roots, platform proxy and redirect rules. Use only for platform requests.
func NewPlatformHTTPClient(config platformhttp.Config) *http.Client {
	return SafeRedirects(&http.Client{
		Transport:     config.NewTransport(),
		Timeout:       30 * time.Second,
		CheckRedirect: CheckPlatformRedirect,
	})
}
