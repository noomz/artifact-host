// Package deploy holds production config. These tests check the parts of it
// that the app's guarantees depend on.
package deploy

import (
	"net/netip"
	"os"
	"regexp"
	"strings"
	"testing"
)

func read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// block returns the body of the first `{ ... }` block whose header starts with
// prefix. Config here has no braces inside strings, so counting is enough.
func block(t *testing.T, conf, prefix string) string {
	t.Helper()
	i := strings.Index(conf, prefix)
	if i < 0 {
		t.Fatalf("no block %q", prefix)
	}
	open := strings.Index(conf[i:], "{")
	if open < 0 {
		t.Fatalf("block %q has no body", prefix)
	}
	start := i + open + 1
	depth := 1
	for j := start; j < len(conf); j++ {
		switch conf[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return conf[start:j]
			}
		}
	}
	t.Fatalf("block %q not closed", prefix)
	return ""
}

func servers(t *testing.T, conf string) []string {
	t.Helper()
	var out []string
	for rest := conf; ; {
		i := strings.Index(rest, "server {")
		if i < 0 {
			return out
		}
		body := block(t, rest[i:], "server {")
		out = append(out, body)
		rest = rest[i+len("server {")+len(body):]
	}
}

func hasDirective(body, directive string) bool {
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(directive) + `\s*;`)
	return re.MatchString(body)
}

// V10: nginx does not log share-link paths.
func TestContentConfDoesNotLogLinkPaths(t *testing.T) {
	conf := read(t, "nginx-content.conf")
	srv := servers(t, conf)
	if len(srv) != 2 {
		t.Fatalf("want 2 server blocks, got %d", len(srv))
	}
	var tls, plain string
	for _, s := range srv {
		if strings.Contains(s, "listen 443 ssl") {
			tls = s
		} else {
			plain = s
		}
	}
	if tls == "" || plain == "" {
		t.Fatal("want one TLS and one plain HTTP server block")
	}
	if !hasDirective(plain, "access_log off") {
		t.Error("plain HTTP server must not log: its redirect sees link tokens too")
	}
	link := block(t, tls, "location ^~ /__ah/link/")
	if !hasDirective(link, "access_log off") {
		t.Error("/__ah/link/ location must set access_log off")
	}
	if !hasDirective(link, "error_log /dev/null") {
		t.Error("/__ah/link/ location must send error_log to /dev/null")
	}
	if !strings.Contains(link, "proxy_pass http://127.0.0.1:8088") {
		t.Error("/__ah/link/ location must proxy to the app")
	}
}

// Host routing (V5), Secure cookies (V7), and the per-IP limit (V9) read these.
func TestContentConfForwardsHeadersTheAppReads(t *testing.T) {
	tls := ""
	for _, s := range servers(t, read(t, "nginx-content.conf")) {
		if strings.Contains(s, "listen 443 ssl") {
			tls = s
		}
	}
	for _, d := range []string{
		"proxy_set_header Host $host",
		"proxy_set_header X-Forwarded-Proto $scheme",
		"proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for",
	} {
		if !hasDirective(tls, d) {
			t.Errorf("TLS server missing %q", d)
		}
	}
}

// V16: both DB files are copied after the old container stops and before the
// new one, which migrates them, starts.
func TestInstallBacksUpDBBeforeNewContainerStarts(t *testing.T) {
	install := read(t, "install-proxy-a.sh")
	steps := []string{
		`"${compose[@]}" build`,
		`"${compose[@]}" stop`,
		`-name 'artifact-host.db*' -exec cp -a`,
		`-name 'site-data.db*' -exec cp -a`,
		`"${compose[@]}" up -d`,
	}
	last := -1
	for _, s := range steps {
		i := strings.Index(install, s)
		if i < 0 {
			t.Fatalf("install-proxy-a.sh missing %q", s)
		}
		if i < last {
			t.Fatalf("install-proxy-a.sh runs %q out of order", s)
		}
		last = i
	}
	if n := strings.Count(install, "up -d"); n != 1 {
		t.Fatalf("install-proxy-a.sh starts containers %d times, want once after the backup", n)
	}
}

// I.deploy: compose, cert script, nginx, and install script name one domain.
func TestContentDomainMatchesAcrossDeployFiles(t *testing.T) {
	m := regexp.MustCompile(`(?m)^\s*ARTIFACT_HOST_CONTENT_DOMAIN:\s*(\S+)\s*$`).FindStringSubmatch(read(t, "docker-compose.yml"))
	if m == nil {
		t.Fatal("docker-compose.yml does not set ARTIFACT_HOST_CONTENT_DOMAIN")
	}
	d := m[1]
	if c := regexp.MustCompile(`(?m)^CONTENT_DOMAIN=(\S+)$`).FindStringSubmatch(read(t, "setup-wildcard-cert.sh")); c == nil || c[1] != d {
		t.Errorf("setup-wildcard-cert.sh CONTENT_DOMAIN %v, want %q", c, d)
	}
	conf := read(t, "nginx-content.conf")
	for _, want := range []string{
		"server_name *." + d + ";",
		"/etc/letsencrypt/live/" + d + "/fullchain.pem",
		"/etc/letsencrypt/live/" + d + "/privkey.pem",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("nginx-content.conf missing %q", want)
		}
	}
	install := read(t, "install-proxy-a.sh")
	for _, want := range []string{"/etc/letsencrypt/live/" + d + "/fullchain.pem", "nginx-content.conf", "." + d + "/"} {
		if !strings.Contains(install, want) {
			t.Errorf("install-proxy-a.sh missing %q", want)
		}
	}
}

// yamlBlock returns the lines indented under the line equal to key (with its
// indentation), up to the next line indented as far or less. Compose here
// has no multi-line strings, so indentation is enough.
func yamlBlock(t *testing.T, text, key string) string {
	t.Helper()
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.TrimRight(l, " ") != key {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " "))
		var out []string
		for _, m := range lines[i+1:] {
			if strings.TrimSpace(m) != "" && !strings.HasPrefix(strings.TrimSpace(m), "#") && len(m)-len(strings.TrimLeft(m, " ")) <= indent {
				break
			}
			out = append(out, m)
		}
		return strings.Join(out, "\n")
	}
	t.Fatalf("no %q in compose", key)
	return ""
}

// yamlKeys lists the keys directly under a block, at its first indentation.
func yamlKeys(block string) []string {
	var keys []string
	indent := -1
	for _, l := range strings.Split(block, "\n") {
		s := strings.TrimSpace(l)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		n := len(l) - len(strings.TrimLeft(l, " "))
		if indent < 0 {
			indent = n
		}
		if n == indent {
			keys = append(keys, strings.SplitN(s, ":", 2)[0])
		}
	}
	return keys
}

func yamlList(block string) []string {
	var out []string
	for _, l := range strings.Split(block, "\n") {
		if s := strings.TrimSpace(l); strings.HasPrefix(s, "- ") {
			out = append(out, strings.TrimPrefix(s, "- "))
		}
	}
	return out
}

// V19: the renderer sidecar holds nothing worth stealing and reaches only
// ah. Its keys are an allowlist, so env_file, environment, volumes, ports,
// privileged, network_mode, or a socket mount fail here.
func TestRendererSidecarIsIsolated(t *testing.T) {
	compose := read(t, "docker-compose.yml")
	r := yamlBlock(t, compose, "  renderer:")
	allowed := map[string]bool{"image": true, "restart": true, "entrypoint": true, "command": true, "mem_limit": true, "pids_limit": true, "read_only": true, "tmpfs": true, "cap_drop": true, "security_opt": true, "networks": true}
	for _, k := range yamlKeys(r) {
		if !allowed[k] {
			t.Errorf("renderer sets %q; the sidecar may hold no credential, data, port, or extra privilege", k)
		}
	}
	for _, must := range []string{"mem_limit", "read_only", "cap_drop"} {
		if !strings.Contains(r, "    "+must+":") {
			t.Errorf("renderer has no %s", must)
		}
	}
	if got := yamlList(yamlBlock(t, r, "    networks:")); len(got) != 1 || got[0] != "render" {
		t.Errorf("renderer networks %v, want only render", got)
	}
	if !regexp.MustCompile(`(?m)^    internal: true$`).MatchString(yamlBlock(t, yamlBlock(t, compose, "networks:"), "  render:")) {
		t.Error("render network is not internal")
	}
	if got := yamlList(yamlBlock(t, yamlBlock(t, compose, "  ah:"), "    networks:")); strings.Join(got, ",") != "default,render" {
		t.Errorf("ah networks %v, want default and render", got)
	}
	if m := regexp.MustCompile(`(?m)^    image: (\S+)$`).FindStringSubmatch(r); m == nil || strings.HasSuffix(m[1], ":latest") || !strings.Contains(m[1], ":") {
		t.Errorf("renderer image %v must be pinned to a tested tag", m)
	}
}

// V19: Chromium fails every request ah does not intercept, and the flags
// reach it as single arguments.
func TestRendererChromiumFlags(t *testing.T) {
	r := yamlBlock(t, read(t, "docker-compose.yml"), "  renderer:")
	flags := yamlList(yamlBlock(t, r, "    command:"))
	for _, want := range []string{
		"--proxy-server=127.0.0.1:9",
		"--proxy-bypass-list=<-loopback>",
		"--host-resolver-rules=MAP * ~NOTFOUND",
	} {
		found := false
		for _, f := range flags {
			found = found || f == want
		}
		if !found {
			t.Errorf("renderer command lacks %q", want)
		}
	}
	// "$$@" is compose for "$@": quoted, so "MAP * ~NOTFOUND" stays one
	// argument instead of being split and globbed.
	entry := yamlBlock(t, r, "    entrypoint:")
	if !strings.Contains(entry, `/headless-shell/headless-shell `) || !strings.Contains(entry, `"$$@"`) {
		t.Errorf("renderer entrypoint must exec headless-shell with \"$$@\": %s", entry)
	}
	if strings.Contains(entry, "--remote-debugging-address") {
		t.Error("Chromium must listen on loopback only; socat bridges the port")
	}
}

// I.thumb: ah finds the sidecar by its service name on the internal network.
func TestRendererURLPointsAtSidecar(t *testing.T) {
	ah := yamlBlock(t, read(t, "docker-compose.yml"), "  ah:")
	if !regexp.MustCompile(`(?m)^      ARTIFACT_HOST_RENDERER_URL: http://renderer:9222$`).MatchString(ah) {
		t.Error("ah does not set ARTIFACT_HOST_RENDERER_URL to http://renderer:9222")
	}
}

// V9: login limits read X-Forwarded-For only from nginx. nginx reaches ah
// through the published port, so from the default network's gateway; that
// network is pinned, its gateway is the one trusted proxy, and the renderer's
// network does not overlap it.
func TestTrustedProxyIsThePinnedGateway(t *testing.T) {
	compose := read(t, "docker-compose.yml")
	nets := yamlBlock(t, compose, "networks:")
	subnet := func(name string) netip.Prefix {
		t.Helper()
		m := regexp.MustCompile(`(?m)^\s*- subnet: (\S+)$`).FindStringSubmatch(yamlBlock(t, nets, "  "+name+":"))
		if m == nil {
			t.Fatalf("network %s has no pinned subnet", name)
		}
		p, err := netip.ParsePrefix(m[1])
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	def, render := subnet("default"), subnet("render")
	if def.Overlaps(render) {
		t.Errorf("default %s overlaps render %s", def, render)
	}
	m := regexp.MustCompile(`(?m)^      ARTIFACT_HOST_TRUSTED_PROXIES: (\S+)$`).FindStringSubmatch(yamlBlock(t, compose, "  ah:"))
	if m == nil {
		t.Fatal("ah does not set ARTIFACT_HOST_TRUSTED_PROXIES")
	}
	if want := def.Addr().Next().String() + "/32"; m[1] != want {
		t.Errorf("ARTIFACT_HOST_TRUSTED_PROXIES %s, want the default gateway %s only", m[1], want)
	}
}
