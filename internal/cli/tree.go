package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const (
	projectUsage = "usage: ah project create NAME [--team T] [--visibility V] | ah project list | ah project rename ID NAME | ah project delete ID [--recursive]"
	folderUsage  = "usage: ah folder create PROJECT_ID NAME [--parent FOLDER_ID]"
	moveUsage    = "usage: ah move ID --to PROJECT_OR_FOLDER_ID"
)

// apiCommand parses a subcommand's flags and positional arguments and checks
// that the server URL and token are set and that want positionals were given.
type apiCommand struct {
	fs    *flag.FlagSet
	base  *string
	token *string
}

func newAPICommand(name string) apiCommand {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	return apiCommand{
		fs:    fs,
		base:  fs.String("url", os.Getenv("ARTIFACT_HOST_URL"), "server URL"),
		token: fs.String("token", os.Getenv("ARTIFACT_HOST_TOKEN"), "user token"),
	}
}

func (c apiCommand) parse(args []string, want int, usage string) ([]string, bool) {
	positional, err := parseInterspersed(c.fs, args)
	if err != nil {
		return nil, false
	}
	if *c.base == "" || *c.token == "" || len(positional) != want {
		fmt.Fprintln(os.Stderr, usage+" (URL and user token required)")
		return nil, false
	}
	return positional, true
}

// request builds an authorized request. A nil body sends none.
func (c apiCommand) request(method, path string, body any) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(*c.base, "/")+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+*c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c apiCommand) send(method, path string, body any) int {
	req, err := c.request(method, path, body)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return dump(req)
}

func cmdProject(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, projectUsage)
		return 2
	}
	c := newAPICommand("project " + args[0])
	switch args[0] {
	case "create":
		team := c.fs.String("team", "", "owning team id")
		visibility := c.fs.String("visibility", "", "public|team|owner|inherit")
		pos, ok := c.parse(args[1:], 1, projectUsage)
		if !ok {
			return 2
		}
		body := map[string]string{"name": pos[0]}
		if *team != "" {
			body["owner_team_id"] = *team
		}
		if *visibility != "" {
			body["visibility"] = *visibility
		}
		return c.send(http.MethodPost, "/v1/projects", body)
	case "list":
		if _, ok := c.parse(args[1:], 0, projectUsage); !ok {
			return 2
		}
		return c.send(http.MethodGet, "/v1/projects", nil)
	case "rename":
		pos, ok := c.parse(args[1:], 2, projectUsage)
		if !ok {
			return 2
		}
		return c.send(http.MethodPatch, "/v1/projects/"+url.PathEscape(pos[0]), map[string]string{"name": pos[1]})
	case "delete":
		recursive := c.fs.Bool("recursive", false, "delete everything in the project")
		pos, ok := c.parse(args[1:], 1, projectUsage)
		if !ok {
			return 2
		}
		path := "/v1/projects/" + url.PathEscape(pos[0])
		if *recursive {
			path += "?recursive=true"
		}
		return c.send(http.MethodDelete, path, nil)
	default:
		fmt.Fprintln(os.Stderr, projectUsage)
		return 2
	}
}

func cmdFolder(args []string) int {
	if len(args) < 1 || args[0] != "create" {
		fmt.Fprintln(os.Stderr, folderUsage)
		return 2
	}
	c := newAPICommand("folder create")
	parent := c.fs.String("parent", "", "parent folder id (default: the project)")
	pos, ok := c.parse(args[1:], 2, folderUsage)
	if !ok {
		return 2
	}
	body := map[string]string{"name": pos[1]}
	if *parent != "" {
		body["parent_id"] = *parent
	}
	return c.send(http.MethodPost, "/v1/projects/"+url.PathEscape(pos[0])+"/folders", body)
}

// cmdMove moves a site, or a folder when no site has that ID.
func cmdMove(args []string) int {
	c := newAPICommand("move")
	to := c.fs.String("to", "", "destination project or folder id")
	pos, ok := c.parse(args, 1, moveUsage)
	if !ok || *to == "" {
		if ok {
			fmt.Fprintln(os.Stderr, moveUsage)
		}
		return 2
	}
	body := map[string]string{"parent_id": *to}
	req, err := c.request(http.MethodPatch, "/v1/sites/"+url.PathEscape(pos[0]), body)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	res, err := http.DefaultClient.Do(req)
	if err == nil && res.StatusCode == http.StatusNotFound {
		res.Body.Close()
		return c.send(http.MethodPatch, "/v1/folders/"+url.PathEscape(pos[0]), body)
	}
	return printResponse(res, err)
}
