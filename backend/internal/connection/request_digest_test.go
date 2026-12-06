package connection

import "testing"

func TestRequestDigestMatchesStoredFormat(t *testing.T) {
	input := struct {
		ID   string `json:"id"`
		Note string `json:"note"`
	}{"fixed", "<stored>"}
	const before = "552b4158013415e87fe7cd6fe315ac6a204b5f21231fb45dd68312d6d9f738ea"
	digest, err := requestDigest(input)
	if err != nil || digest != before {
		t.Fatalf("stored digest changed: %s (%v)", digest, err)
	}
}
