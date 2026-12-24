package useragent

import (
	"net/http"
	"testing"
)

func TestSetIdentifiesTheBuild(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })

	SetVersion("1.2.3")
	SetVersion("") // an empty version must not blank out the product token
	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	Set(req)
	want := "ouracli/1.2.3 (+https://github.com/ouracli/oura)"
	if got := req.Header.Get("User-Agent"); got != want {
		t.Errorf("User-Agent = %q, want %q", got, want)
	}
}
