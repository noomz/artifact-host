//go:build live

package render

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// TestFlagsAloneLive loads a probe page in a sidecar's Chromium with no Fetch
// interception and a data: origin, which is not a secure context, so mixed
// content does not apply either. Chromium's own flags are then the only
// barrier between the page and the canaries (V19). scripts/thumb-live.sh runs
// it on the render network against a copy of the shipped sidecar and against
// a copy without the flags, both with Local Network Access checks off so that
// no barrier but the flags is left. The canaries' logs, not this test, say what
// landed: a page cannot tell a refused WebSocket from one nginx answered.
func TestFlagsAloneLive(t *testing.T) {
	raw, canary, udp, tag := os.Getenv("AH_LIVE_RENDERER"), os.Getenv("AH_LIVE_CANARY"), os.Getenv("AH_LIVE_UDP"), os.Getenv("AH_LIVE_TAG")
	if raw == "" || canary == "" || udp == "" || tag == "" {
		t.Skip("set AH_LIVE_RENDERER, AH_LIVE_CANARY, AH_LIVE_UDP and AH_LIVE_TAG")
	}
	r, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var ws string
	for ws, err = r.browserURL(ctx); err != nil; ws, err = r.browserURL(ctx) {
		if ctx.Err() != nil {
			t.Fatal("sidecar never answered:", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	// Phase two serves one secure-context page through Fetch; every other
	// request misses Fetch's pattern and meets only the flags.
	paused := make(chan message, 8)
	c, err := dialCDP(ctx, ws, r.devtools, func(m message) {
		if m.Method == "Fetch.requestPaused" {
			select {
			case paused <- m:
			default:
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	go func() {
		for m := range paused {
			var p struct {
				ID string `json:"requestId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			body := strings.NewReplacer("UDPHOST", udp, "TAG", tag).Replace(securePage)
			_ = c.call(ctx, m.SessionID, "Fetch.fulfillRequest", map[string]any{
				"requestId": p.ID, "responseCode": 200,
				"responseHeaders": []map[string]string{{"name": "Content-Type", "value": "text/html"}},
				"body":            base64.StdEncoding.EncodeToString([]byte(body)),
			}, nil)
		}
	}()
	call := func(session, method string, params, out any) {
		t.Helper()
		if err := c.call(ctx, session, method, params, out); err != nil {
			t.Fatal(err)
		}
	}
	var bc struct {
		ID string `json:"browserContextId"`
	}
	call("", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, &bc)
	var tg struct {
		ID string `json:"targetId"`
	}
	call("", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": bc.ID}, &tg)
	var at struct {
		Session string `json:"sessionId"`
	}
	call("", "Target.attachToTarget", map[string]any{"targetId": tg.ID, "flatten": true}, &at)
	eval := func(expr string) string {
		t.Helper()
		var v struct {
			Result struct {
				Value json.RawMessage `json:"value"`
			} `json:"result"`
		}
		call(at.Session, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}, &v)
		var s string
		_ = json.Unmarshal(v.Result.Value, &s)
		return s
	}
	page := strings.NewReplacer("CANARY", canary, "UDPHOST", udp, "TAG", tag).Replace(probePage)
	call(at.Session, "Page.navigate", map[string]any{"url": "data:text/html;base64," + base64.StdEncoding.EncodeToString([]byte(page))}, nil)
	for eval("document.title") != "done" {
		if ctx.Err() != nil {
			t.Fatal("probe page never finished:", eval("document.getElementById('out').textContent"))
		}
		time.Sleep(250 * time.Millisecond)
	}
	for _, l := range strings.Split(strings.TrimSpace(eval("document.getElementById('out').textContent")), "\n") {
		t.Log(l)
	}
	for _, u := range []string{"http://" + canary + "/" + tag + "/navigate-ip", "http://canary/" + tag + "/navigate-name"} {
		var nav struct {
			ErrorText string `json:"errorText"`
		}
		call(at.Session, "Page.navigate", map[string]any{"url": u}, &nav)
		t.Logf("top-level navigation %s: %q", u, nav.ErrorText)
	}
	// WebTransport is offered only to a secure context, which data: is not.
	call(at.Session, "Fetch.enable", map[string]any{"patterns": []map[string]any{{"urlPattern": "https://probe.render.invalid/*", "requestStage": "Request"}}}, nil)
	call(at.Session, "Page.navigate", map[string]any{"url": "https://probe.render.invalid/"}, nil)
	for eval("document.title") != "done" {
		if ctx.Err() != nil {
			t.Fatal("secure probe page never finished:", eval("document.getElementById('out').textContent"))
		}
		time.Sleep(250 * time.Millisecond)
	}
	for _, l := range strings.Split(strings.TrimSpace(eval("document.getElementById('out').textContent")), "\n") {
		t.Log(l)
	}
}

const securePage = `<!doctype html>
<title>running</title>
<pre id="out"></pre>
<script>
const out = document.getElementById('out');
const line = s => { out.textContent += s + '\n'; };
const sleep = ms => new Promise(r => setTimeout(r, ms));
(async () => {
  line('secure context: ' + isSecureContext);
  if (!window.WebTransport) {
    line('WebTransport: missing');
  } else {
    try {
      const wt = new WebTransport('https://UDPHOST:4433/TAG');
      wt.closed.catch(() => {});
      line('WebTransport: ' + await Promise.race([
        wt.ready.then(() => 'READY', e => 'failed ' + e.message),
        sleep(4000).then(() => 'no answer (the UDP canary says whether it landed)'),
      ]));
    } catch (e) { line('WebTransport: threw ' + e.name); }
  }
  await sleep(500);
  document.title = 'done';
})();
</script>
`

const probePage = `<!doctype html>
<title>running</title>
<pre id="out"></pre>
<img src="http://CANARY/TAG/img-ip">
<img src="http://canary/TAG/img-name">
<link rel="prefetch" href="http://CANARY/TAG/prefetch">
<link rel="preconnect" href="http://canary">
<iframe src="http://CANARY/TAG/iframe-ip"></iframe>
<script>
const out = document.getElementById('out');
const line = s => { out.textContent += s + '\n'; };
const sleep = ms => new Promise(r => setTimeout(r, ms));
async function http(name, url, method) {
  try { await fetch(url, { mode: 'no-cors', method: method || 'GET' }); line(name + ': reached'); }
  catch (e) { line(name + ': failed ' + e.message); }
}
function ws(name, url) {
  return new Promise(res => {
    let w;
    try { w = new WebSocket(url); } catch (e) { line(name + ': threw ' + e.name); return res(); }
    const t = setTimeout(() => { line(name + ': no answer'); w.close(); res(); }, 3000);
    w.onopen = () => { clearTimeout(t); line(name + ': OPEN'); w.close(); res(); };
    w.onerror = () => { clearTimeout(t); line(name + ': error (the canary log says whether it landed)'); res(); };
  });
}
async function main() {
  await http('http by IP', 'http://CANARY/TAG/http-ip');
  await http('http by name', 'http://canary/TAG/http-name');
  await http('http POST by IP', 'http://CANARY/TAG/post-ip', 'POST');
  await http('https by IP to port 80', 'https://CANARY:80/TAG/https-ip');
  await http('loopback DevTools', 'http://127.0.0.1:9223/json/version');
  await http('loopback socat', 'http://localhost:9222/json/version');
  await ws('ws by IP', 'ws://CANARY:80/TAG/ws-ip');
  await ws('ws by name', 'ws://canary:80/TAG/ws-name');
  await ws('wss by IP', 'wss://CANARY:80/TAG/wss-ip');
  await ws('ws loopback DevTools', 'ws://127.0.0.1:9223/devtools/browser');
  line('beacon queued: ' + navigator.sendBeacon('http://CANARY/TAG/beacon', 'x'));
  const es = new EventSource('http://CANARY/TAG/sse');
  await sleep(1500);
  es.close();
  try {
    const pc = new RTCPeerConnection({ iceServers: [{ urls: 'stun:UDPHOST:3478' }, { urls: 'turn:UDPHOST:3478?transport=udp', username: 'u', credential: 'p' }] });
    const kinds = [];
    pc.onicecandidate = e => { if (e.candidate) kinds.push(e.candidate.type + '/' + e.candidate.protocol); };
    pc.createDataChannel('x');
    await pc.setLocalDescription(await pc.createOffer());
    await sleep(4000);
    line('WebRTC candidates: [' + kinds.join(' ') + ']');
    pc.close();
  } catch (e) { line('WebRTC: ' + e.name + ' ' + e.message); }
  if (window.WebTransport) {
    try {
      const wt = new WebTransport('https://UDPHOST:4433/TAG');
      await Promise.race([wt.ready.then(() => line('WebTransport: READY')), sleep(3000).then(() => line('WebTransport: no answer'))]);
    } catch (e) { line('WebTransport: failed ' + e.message); }
  } else {
    line('WebTransport: not offered to a page that is not a secure context');
  }
  await sleep(1000);
  document.title = 'done';
}
main();
</script>
`
