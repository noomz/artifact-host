package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"
)

// testdata/macos-bsdtar.tar is `tar -cf x.tar -C site .` from macOS bsdtar
// 3.5.3 over index.html, assets/app.css and .DS_Store, each carrying extended
// attributes. bsdtar writes those as pax records plus an AppleDouble "._name"
// entry before every file.
func TestHTTPPublishAcceptsMacOSTar(t *testing.T) {
	_, ts, admin := testServer(t)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/users", bytes.NewBufferString(`{"name":"ada"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var created struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(res.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile("testdata/macos-bsdtar.tar")
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sites", bytes.NewReader(body))
	pub.Header.Set("Authorization", "Bearer "+created.Token)
	pub.Header.Set("Visibility", "public")
	pres, err := http.DefaultClient.Do(pub)
	if err != nil {
		t.Fatal(err)
	}
	defer pres.Body.Close()
	if pres.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(pres.Body)
		t.Fatalf("publish %d %s", pres.StatusCode, b)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(pres.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{"index.html": "<h1>hi</h1>", "assets/app.css": "body{}"} {
		got, err := http.Get(out.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(got.Body)
		got.Body.Close()
		if got.StatusCode != http.StatusOK || string(b) != want {
			t.Errorf("GET %s: %d %q, want 200 %q", path, got.StatusCode, b, want)
		}
	}
	for _, path := range []string{"._index.html", "._.", ".DS_Store", "._.DS_Store", "._assets", "assets/._app.css"} {
		got, err := http.Get(out.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		got.Body.Close()
		if got.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, got.StatusCode)
		}
	}
}
