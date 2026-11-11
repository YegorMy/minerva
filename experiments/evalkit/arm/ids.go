package arm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// frameHash is the unambiguous tuple hash used for every derived id and the transcript
// chain: the domain and each part are length-prefixed, so no choice of separator
// characters in the parts can make two different tuples collide.
func frameHash(domain string, parts ...string) string {
	h := sha256.New()
	put := func(s string) { fmt.Fprintf(h, "%d:%s", len(s), s) }
	put(domain)
	fmt.Fprintf(h, "%d;", len(parts))
	for _, p := range parts {
		put(p)
	}
	return hex.EncodeToString(h.Sum(nil))
}
