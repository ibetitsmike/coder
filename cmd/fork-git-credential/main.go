// Command fork-git-credential exchanges a Coder session for up to one minute
// of OpenStorage access. Git must send the path (credential.useHttpPath=true).
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/codersdk"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] != "get" {
		return
	}
	h := helper{
		server:       os.Getenv("CODER_URL"),
		session:      os.Getenv("CODER_SESSION_TOKEN"),
		organization: os.Getenv("CODER_FORK_GIT_ORGANIZATION"),
		binding:      os.Getenv("CODER_FORK_GIT_BINDING"),
	}
	if err := h.get(context.Background(), os.Stdin, os.Stdout); err != nil {
		// Stop Git from falling back to another helper or an interactive prompt.
		fmt.Println("quit=true")
	}
}

type helper struct {
	server, session, organization, binding string
	client                                 http.Client
}

func (h *helper) get(ctx context.Context, in io.Reader, out io.Writer) error {
	denied := errors.New("Git credential denied")
	server, err := url.Parse(h.server)
	if err != nil || server.Hostname() == "" || strings.TrimSuffix(h.server, "/") != "https://"+server.Host ||
		h.session == "" || uuid.Validate(h.organization) != nil || uuid.Validate(h.binding) != nil {
		return denied
	}
	fields := make(map[string]string)
	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		if scanner.Text() == "" {
			break
		}
		key, value, ok := strings.Cut(scanner.Text(), "=")
		if !ok {
			return denied
		}
		switch key {
		case "protocol", "host", "path", "username":
			if _, exists := fields[key]; exists {
				return denied
			}
			fields[key] = value
		}
	}
	if scanner.Err() != nil || fields["protocol"] != "https" || fields["host"] == "" || fields["path"] == "" || (fields["username"] != "" && fields["username"] != "t") {
		return denied
	}
	remote := (&url.URL{Scheme: "https", Host: fields["host"], Path: "/" + fields["path"]}).String()
	body, _ := json.Marshal(map[string]string{"url": remote})
	endpoint := server.JoinPath("api/v2/organizations", h.organization, "compute/execute", h.binding)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return denied
	}
	req.Header.Set(codersdk.SessionTokenHeader, h.session)
	req.Header.Set("Content-Type", "application/json")
	h.client.Timeout = 15 * time.Second
	h.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := h.client.Do(req)
	if err != nil {
		return denied
	}
	defer res.Body.Close()
	var cred struct {
		URL      string `json:"url"`
		Password string `json:"password"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&cred) != nil ||
		cred.URL != remote || cred.Password == "" || strings.ContainsAny(cred.Password, "\r\n\x00") {
		return denied
	}
	_, err = fmt.Fprintf(out, "username=t\npassword=%s\n\n", cred.Password)
	return err
}
