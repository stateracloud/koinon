// SPDX-License-Identifier: Apache-2.0

package passport

import "net/url"

// IssuerOf is the origin of publicURL, the issuer of the install's passports (ADR 0073 P3.4), or "" when
// publicURL is not an http or https URL with a host. koinon-api serves the issuer documents under it, and a
// Verifier accepts it as its Config.Issuer: IssuerOf returns "" for any origin that checkIssuer refuses, so the
// documents never name an issuer the verifier would not take. A host that is not ASCII is one: the verifier
// would only take it percent-escaped, a name no receiver fetches or compares. The operator gives its A-label
// (xn--) form.
func IssuerOf(publicURL string) string {
	u, err := url.Parse(publicURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return ""
	}
	issuer := u.Scheme + "://" + u.Host
	if checkIssuer(issuer) != nil {
		return ""
	}
	return issuer
}
