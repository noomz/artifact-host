package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/httpapi"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/render"
	"github.com/noomz/artifact-host/internal/sites"
)

func Main(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: ah serve|publish|list|search|rename|project|folder|move|tag|password|link|access|data|quota|user|team|admin")
		return 2
	}
	switch args[0] {
	case "serve":
		return cmdServe(args[1:])
	case "publish":
		return cmdPublish(args[1:])
	case "list":
		return cmdList(args[1:])
	case "search":
		return cmdSearch(args[1:])
	case "rename":
		return cmdRename(args[1:])
	case "project":
		return cmdProject(args[1:])
	case "folder":
		return cmdFolder(args[1:])
	case "move":
		return cmdMove(args[1:])
	case "tag":
		return cmdTag(args[1:])
	case "password":
		return cmdPassword(args[1:])
	case "link":
		return cmdLink(args[1:])
	case "access":
		return cmdAccess(args[1:])
	case "data":
		return cmdData(args[1:])
	case "quota":
		return cmdQuota(args[1:])
	case "user":
		return cmdUser(args[1:])
	case "team":
		return cmdTeam(args[1:])
	case "admin":
		return cmdAdmin(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown command %s\n", args[0])
		return 2
	}
}

func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := fs.String("listen", env("ARTIFACT_HOST_LISTEN", ":8080"), "listen address")
	sqlite := fs.String("sqlite", env("ARTIFACT_HOST_SQLITE", "artifact-host.db"), "sqlite path")
	dataSQLite := fs.String("data-sqlite", os.Getenv("ARTIFACT_HOST_DATA_SQLITE"), "site data sqlite path (default site-data.db beside --sqlite)")
	base := fs.String("base-url", env("ARTIFACT_HOST_BASE_URL", "http://localhost:8080"), "public base URL")
	contentDomain := fs.String("content-domain", os.Getenv("ARTIFACT_HOST_CONTENT_DOMAIN"), "parent domain of per-site content hosts (empty disables them)")
	bucket := fs.String("s3-bucket", os.Getenv("ARTIFACT_HOST_S3_BUCKET"), "S3 bucket")
	endpoint := fs.String("s3-endpoint", os.Getenv("ARTIFACT_HOST_S3_ENDPOINT"), "S3 endpoint (minio)")
	region := fs.String("s3-region", env("ARTIFACT_HOST_S3_REGION", "us-east-1"), "S3 region")
	prefix := fs.String("s3-prefix", os.Getenv("ARTIFACT_HOST_S3_PREFIX"), "key prefix")
	pathStyle := fs.Bool("s3-path-style", os.Getenv("ARTIFACT_HOST_S3_PATH_STYLE") != "0", "path-style S3")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	admin := os.Getenv("ARTIFACT_HOST_ADMIN_TOKEN")
	if err := httpapi.ValidateAdminToken(admin); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *bucket == "" {
		fmt.Fprintln(os.Stderr, "--s3-bucket or ARTIFACT_HOST_S3_BUCKET is required")
		return 2
	}
	content, err := httpapi.ParseContentDomain(*contentDomain, *base)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	retention, err := sites.ParseRetention(os.Getenv("ARTIFACT_HOST_KEEP_VERSIONS"), os.Getenv("ARTIFACT_HOST_PRUNE"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	defaultQuota, err := sites.ParseDefaultQuota(os.Getenv("ARTIFACT_HOST_DEFAULT_QUOTA"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	trusted, err := httpapi.ParseTrustedProxies(os.Getenv("ARTIFACT_HOST_TRUSTED_PROXIES"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "ARTIFACT_HOST_TRUSTED_PROXIES:", err)
		return 2
	}
	db, err := meta.Open(*sqlite)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer db.Close()
	if *dataSQLite == "" {
		*dataSQLite = filepath.Join(filepath.Dir(*sqlite), "site-data.db")
	}
	data, err := meta.OpenData(*dataSQLite)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer data.Close()
	s3, err := blob.NewS3(context.Background(), blob.S3Opts{
		Bucket:    *bucket,
		Prefix:    *prefix,
		Endpoint:  *endpoint,
		Region:    *region,
		PathStyle: *pathStyle,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	h := sites.New(db, data, s3)
	h.Retention = retention
	h.DefaultQuota = defaultQuota
	if raw := os.Getenv("ARTIFACT_HOST_RENDERER_URL"); raw != "" {
		r, err := render.New(raw)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ARTIFACT_HOST_RENDERER_URL:", err)
			return 2
		}
		h.Renderer = r
	}
	// SIGINT or SIGTERM drains requests and stops the workers, then returns,
	// so the deferred Close calls flush both DB files.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var workers sync.WaitGroup
	if h.Renderer != nil {
		workers.Add(1)
		go func() { defer workers.Done(); h.RunThumbs(ctx) }()
	}
	workers.Add(1)
	go func() { defer workers.Done(); h.RunReconciler(ctx, 10*time.Minute) }()
	srv := httpapi.New(h, admin, *base)
	srv.ContentDomain = content
	srv.TrustedProxies = trusted
	if len(trusted) == 0 {
		fmt.Fprintln(os.Stderr, "ARTIFACT_HOST_TRUSTED_PROXIES is empty: X-Forwarded-For is ignored and login limits count the peer address")
	}
	server := &http.Server{Addr: *listen, Handler: srv.Handler()}
	served := make(chan error, 1)
	go func() { served <- server.ListenAndServe() }()
	fmt.Fprintf(os.Stderr, "listening %s\n", *listen)
	select {
	case err := <-served:
		fmt.Fprintln(os.Stderr, err)
		return 1
	case <-ctx.Done():
	}
	fmt.Fprintln(os.Stderr, "shutting down")
	// Under Docker's 10 s stop grace period.
	drain, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := server.Shutdown(drain); err != nil {
		fmt.Fprintln(os.Stderr, "shutdown:", err)
	}
	done := make(chan struct{})
	go func() { workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-drain.Done():
		fmt.Fprintln(os.Stderr, "shutdown: workers still running")
	}
	return 0
}

func cmdPublish(args []string) int {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	dir := fs.String("dir", "", "directory to publish")
	vis := fs.String("visibility", "", "public|owner|team (default: public for a new site, unchanged for --site)")
	team := fs.String("team", "", "team id when visibility=team")
	site := fs.String("site", "", "existing site id to replace")
	name := fs.String("name", "", "artifact display name")
	project := fs.String("project", "", "project id (default: your Default project for a new site, unchanged for --site)")
	folder := fs.String("folder", "", "folder id in --project")
	thumbOn := fs.Bool("thumbnail", false, "render a thumbnail of this artifact")
	thumbOff := fs.Bool("no-thumbnail", false, "do not render a thumbnail of this artifact")
	data := fs.String("data", "", "on|off: turn shared site data on or off (default: off for a new site, unchanged for --site)")
	base := fs.String("url", os.Getenv("ARTIFACT_HOST_URL"), "server URL")
	token := fs.String("token", os.Getenv("ARTIFACT_HOST_TOKEN"), "user token")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dir == "" && fs.NArg() >= 1 {
		*dir = fs.Arg(0)
	}
	if *dir == "" || *base == "" || *token == "" {
		fmt.Fprintln(os.Stderr, "publish needs a directory, --url or ARTIFACT_HOST_URL, and --token or ARTIFACT_HOST_TOKEN")
		return 2
	}
	if *thumbOn && *thumbOff {
		fmt.Fprintln(os.Stderr, "publish takes --thumbnail or --no-thumbnail, not both")
		return 2
	}
	if *data != "" && *data != "on" && *data != "off" {
		fmt.Fprintln(os.Stderr, "publish --data takes on or off")
		return 2
	}
	body, err := tarDir(*dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(*base, "/")+"/v1/sites", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+*token)
	if *vis != "" {
		req.Header.Set("Visibility", *vis)
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "name" {
			req.Header["Site-Name"] = []string{url.QueryEscape(*name)}
		}
	})
	if *team != "" {
		req.Header.Set("Team-Id", *team)
	}
	if *site != "" {
		req.Header.Set("Site-Id", *site)
	}
	if *project != "" {
		req.Header.Set("Project-Id", *project)
	}
	if *folder != "" {
		req.Header.Set("Folder-Id", *folder)
	}
	if *thumbOn {
		req.Header.Set("Thumbnails", "on")
	}
	if *thumbOff {
		req.Header.Set("Thumbnails", "off")
	}
	if *data != "" {
		req.Header.Set("Site-Data", *data)
	}
	return dump(req)
}

func cmdList(args []string) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	name := fs.String("name", "", "name substring")
	visibility := fs.String("visibility", "", "public|owner|team")
	scope := fs.String("scope", "all", "all|owned|team")
	base := fs.String("url", os.Getenv("ARTIFACT_HOST_URL"), "server URL")
	token := fs.String("token", os.Getenv("ARTIFACT_HOST_TOKEN"), "user token")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *base == "" || *token == "" || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "list needs URL and user token")
		return 2
	}
	q := url.Values{"name": {*name}, "visibility": {*visibility}, "scope": {*scope}}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(*base, "/")+"/v1/sites?"+q.Encode(), nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+*token)
	return dump(req)
}

func cmdRename(args []string) int {
	fs := flag.NewFlagSet("rename", flag.ContinueOnError)
	base := fs.String("url", os.Getenv("ARTIFACT_HOST_URL"), "server URL")
	token := fs.String("token", os.Getenv("ARTIFACT_HOST_TOKEN"), "user token")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *base == "" || *token == "" || fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "usage: ah rename SITE_ID NEW_NAME (URL and user token required)")
		return 2
	}
	body, err := json.Marshal(map[string]string{"name": fs.Arg(1)})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req, err := http.NewRequest(http.MethodPatch, strings.TrimRight(*base, "/")+"/v1/sites/"+url.PathEscape(fs.Arg(0)), bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+*token)
	req.Header.Set("Content-Type", "application/json")
	return dump(req)
}

func cmdUser(args []string) int {
	if len(args) < 1 || args[0] != "add" {
		fmt.Fprintln(os.Stderr, "usage: ah user add NAME")
		return 2
	}
	fs := flag.NewFlagSet("user add", flag.ContinueOnError)
	url := fs.String("url", os.Getenv("ARTIFACT_HOST_URL"), "server URL")
	admin := fs.String("admin-token", os.Getenv("ARTIFACT_HOST_ADMIN_TOKEN"), "admin token")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 1 || *url == "" || *admin == "" {
		fmt.Fprintln(os.Stderr, "user add needs NAME, ARTIFACT_HOST_URL, ARTIFACT_HOST_ADMIN_TOKEN")
		return 2
	}
	payload, _ := json.Marshal(map[string]string{"name": fs.Arg(0)})
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(*url, "/")+"/v1/users", bytes.NewReader(payload))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+*admin)
	req.Header.Set("Content-Type", "application/json")
	return dump(req)
}

func cmdTeam(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: ah team add NAME | ah team add-member TEAM_ID USER_ID")
		return 2
	}
	url := os.Getenv("ARTIFACT_HOST_URL")
	admin := os.Getenv("ARTIFACT_HOST_ADMIN_TOKEN")
	if url == "" || admin == "" {
		fmt.Fprintln(os.Stderr, "ARTIFACT_HOST_URL and ARTIFACT_HOST_ADMIN_TOKEN required")
		return 2
	}
	switch args[0] {
	case "add":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "usage: ah team add NAME")
			return 2
		}
		payload, _ := json.Marshal(map[string]string{"name": args[1]})
		req, err := http.NewRequest(http.MethodPost, strings.TrimRight(url, "/")+"/v1/teams", bytes.NewReader(payload))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		req.Header.Set("Authorization", "Bearer "+admin)
		req.Header.Set("Content-Type", "application/json")
		return dump(req)
	case "add-member":
		if len(args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: ah team add-member TEAM_ID USER_ID")
			return 2
		}
		payload, _ := json.Marshal(map[string]string{"user_id": args[2]})
		req, err := http.NewRequest(http.MethodPost, strings.TrimRight(url, "/")+"/v1/teams/"+args[1]+"/members", bytes.NewReader(payload))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		req.Header.Set("Authorization", "Bearer "+admin)
		req.Header.Set("Content-Type", "application/json")
		return dump(req)
	default:
		fmt.Fprintln(os.Stderr, "usage: ah team add NAME | ah team add-member TEAM_ID USER_ID")
		return 2
	}
}

func dump(req *http.Request) int {
	return printResponse(http.DefaultClient.Do(req))
}

func printResponse(res *http.Response, err error) int {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "%s\n%s\n", res.Status, b)
		return 1
	}
	os.Stdout.Write(b)
	return 0
}

func tarDir(root string) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		base := filepath.Base(rel)
		if strings.HasPrefix(base, ".") && rel != ".well-known" && !strings.HasPrefix(rel, ".well-known/") {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: 0644, Size: int64(len(b))}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
