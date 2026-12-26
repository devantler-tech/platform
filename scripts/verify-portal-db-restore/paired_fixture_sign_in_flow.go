package main

// cspell:words publicsuffix

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/publicsuffix"
)

const restoredSignInWorkspaceHome = "/?lang=en"

type restoredSignInFlow struct {
	portal, broker, provider string
}

func restoredSignInOrigins(run string) (restoredSignInFlow, error) {
	if !digits.MatchString(run) {
		return restoredSignInFlow{}, errRefused
	}
	return restoredSignInFlow{
		portal:   "https://" + pairedFixtureHost(pairedFixturePortalAppName, run),
		broker:   "https://" + pairedFixtureHost(pairedFixtureDexServiceName, run),
		provider: "https://" + pairedFixtureHost(pairedIdentityServiceName, run),
	}, nil
}

// Each fixture user is checked in a separate session. The deleted-user result
// counts only when the unaffected customer can still use the same portal.
func (flow restoredSignInFlow) verify(ctx context.Context, transport http.RoundTripper, password string) error {
	if transport == nil || len(password) < 20 || len(password) > 200 || strings.ContainsAny(password, "\r\n\x00") {
		return refusal{"fixture-sign-in-input"}
	}
	deleted, err := flow.newSession(transport)
	if err != nil {
		return err
	}
	start, err := flow.signInName(ctx, deleted, "fictional-delete@example.test")
	if err != nil || !start.page.accountMissing(flow.provider, start.requestID) {
		return refusal{"fixture-removed-user-sign-in"}
	}
	control, err := flow.newSession(transport)
	if err != nil {
		return err
	}
	start, err = flow.signInName(ctx, control, "fictional-control@example.test")
	if err != nil {
		return refusal{"fixture-control-user-name"}
	}
	return flow.verifyControl(ctx, control, start, password)
}

func (flow restoredSignInFlow) newSession(transport http.RoundTripper) (*http.Client, error) {
	jar, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		return nil, refusal{"fixture-sign-in-cookie-jar"}
	}
	return &http.Client{Transport: transport, Jar: jar, CheckRedirect: flow.follow, Timeout: 45 * time.Second}, nil
}

type restoredSignInStart struct {
	page      restoredSignInPage
	requestID string
}

func (flow restoredSignInFlow) signInName(ctx context.Context, session *http.Client, email string) (restoredSignInStart, error) {
	initial, err := flow.get(ctx, session, "/sign-in?lang=en")
	if err != nil {
		return restoredSignInStart{}, err
	}
	form, err := initial.form(flow.provider, restoredSignInName)
	if err != nil {
		return restoredSignInStart{}, err
	}
	form.values.Set("loginName", email)
	page, err := flow.submit(ctx, session, flow.provider, form)
	return restoredSignInStart{page, form.values.Get("authRequestID")}, err
}

func (flow restoredSignInFlow) verifyControl(ctx context.Context, session *http.Client, start restoredSignInStart, password string) error {
	form, err := start.page.form(flow.provider, restoredSignInPassword)
	if err != nil || form.values.Get("authRequestID") != start.requestID {
		return refusal{"fixture-control-user-password-form"}
	}
	form.values.Set("password", password)
	page, err := flow.submit(ctx, session, flow.provider, form)
	if err != nil {
		return refusal{"fixture-control-user-password"}
	}
	if form, err := page.form(flow.provider, restoredSignInSkipEnrollment); err == nil {
		if form.values.Get("authRequestID") != start.requestID {
			return refusal{"fixture-control-user-enrollment"}
		}
		form.values.Set("skip", "true")
		page, err = flow.submit(ctx, session, flow.provider, form)
		if err != nil {
			return refusal{"fixture-control-user-enrollment"}
		}
	}
	if form, err := page.form(flow.provider, restoredSignInContinue); err == nil {
		if form.values.Get("id") != start.requestID {
			return refusal{"fixture-control-user-continue"}
		}
		page, err = flow.submit(ctx, session, flow.provider, form)
		if err != nil {
			return refusal{"fixture-control-user-continue"}
		}
	}
	if !restoredSignInOrigin(page.href, flow.portal) || page.status != http.StatusOK {
		return refusal{"fixture-control-user-sign-in"}
	}
	workspaces, err := flow.get(ctx, session, "/workspaces?lang=en")
	if err != nil || !workspaces.listsOnlySharedWorkspace(flow.portal) {
		return refusal{"fixture-control-user-workspaces"}
	}
	home, err := flow.get(ctx, session, restoredSignInWorkspaceHome)
	if err != nil || !home.isSharedWorkspaceHome(flow.portal) {
		return refusal{"fixture-control-user-workspace-home"}
	}
	operator, err := flow.get(ctx, session, "/operator/customers?lang=en")
	if err != nil || !restoredSignInOrigin(operator.href, flow.portal) ||
		operator.href.Path != "/operator/customers" || operator.status != http.StatusForbidden {
		return refusal{"fixture-control-user-operator-access"}
	}
	return nil
}

// The portal opens the customer's only workspace at sign-in. Its list then
// marks that workspace as current and links to it, and offers no other one.
func (page restoredSignInPage) listsOnlySharedWorkspace(portal string) bool {
	if page.status != http.StatusOK || !restoredSignInOrigin(page.href, portal) || page.href.Path != "/workspaces" {
		return false
	}
	document, err := html.Parse(bytes.NewReader(page.body))
	if err != nil {
		return false
	}
	var rows, names, links int
	for node := range document.Descendants() {
		if node.Type != html.ElementNode {
			continue
		}
		if node.Data == "input" && restoredSignInAttribute(node, "name") == "workspace" {
			return false
		}
		if node.Data != "li" || !restoredSignInHasClass(node, "operator-access-row") {
			continue
		}
		rows++
		if node.Parent == nil || !restoredSignInHasClass(node.Parent, "client-workspace-list") ||
			restoredSignInAttribute(node, "aria-current") != "true" {
			return false
		}
		for child := range node.Descendants() {
			switch {
			case child.Type != html.ElementNode:
			case child.Data == "strong":
				names++
				if child.FirstChild == nil || child.FirstChild.Type != html.TextNode || child.FirstChild.NextSibling != nil ||
					strings.TrimSpace(child.FirstChild.Data) != "Fictional Shared" {
					return false
				}
			case child.Data == "a":
				links++
				if restoredSignInAttribute(child, "href") != restoredSignInWorkspaceHome {
					return false
				}
			}
		}
	}
	return rows == 1 && names == 1 && links == 1
}

func (page restoredSignInPage) isSharedWorkspaceHome(portal string) bool {
	if page.status != http.StatusOK || !restoredSignInOrigin(page.href, portal) || page.href.Path != "/" {
		return false
	}
	document, err := html.Parse(bytes.NewReader(page.body))
	if err != nil {
		return false
	}
	var matched bool
	for node := range document.Descendants() {
		if node.Type != html.ElementNode || node.Data != "p" || !restoredSignInHasClass(node, "client-workspace") {
			continue
		}
		if matched || node.Parent == nil || !restoredSignInHasClass(node.Parent, "client-home") ||
			node.LastChild == nil || node.LastChild.Type != html.ElementNode || node.LastChild.Data != "strong" ||
			node.LastChild.FirstChild == nil || node.LastChild.FirstChild.Type != html.TextNode ||
			node.LastChild.FirstChild.NextSibling != nil || strings.TrimSpace(node.LastChild.FirstChild.Data) != "Fictional Shared" {
			return false
		}
		matched = true
	}
	return matched
}

func (flow restoredSignInFlow) get(ctx context.Context, session *http.Client, path string) (restoredSignInPage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, flow.portal+path, nil)
	if err != nil {
		return restoredSignInPage{}, errRefused
	}
	return flow.read(session, req)
}

func (flow restoredSignInFlow) submit(ctx context.Context, session *http.Client, origin string, form restoredSignInForm) (restoredSignInPage, error) {
	if !restoredSignInOrigin(form.action, origin) {
		return restoredSignInPage{}, errRefused
	}
	target := *form.action
	var body io.Reader
	if form.method == http.MethodGet {
		target.RawQuery = form.values.Encode()
	} else {
		body = strings.NewReader(form.values.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, form.method, target.String(), body)
	if err != nil {
		return restoredSignInPage{}, errRefused
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		// Never resend form inputs on a redirect.
		req.GetBody = nil
	}
	return flow.read(session, req)
}

func (flow restoredSignInFlow) allows(href *url.URL) bool {
	return restoredSignInOrigin(href, flow.portal) || restoredSignInOrigin(href, flow.broker) ||
		restoredSignInOrigin(href, flow.provider)
}

func (flow restoredSignInFlow) follow(req *http.Request, via []*http.Request) error {
	if len(via) >= 12 || req.Method != http.MethodGet || !flow.allows(req.URL) {
		return errRefused
	}
	req.Header.Del("Origin")
	req.Header.Del("Referer")
	return nil
}

func (flow restoredSignInFlow) read(session *http.Client, req *http.Request) (restoredSignInPage, error) {
	if !flow.allows(req.URL) {
		return restoredSignInPage{}, errRefused
	}
	req.Header.Set("Accept-Language", "en")
	response, err := session.Do(req)
	if err != nil {
		return restoredSignInPage{}, errRefused
	}
	defer func() { _ = response.Body.Close() }()
	const limit = 512 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || len(body) > limit {
		return restoredSignInPage{}, errRefused
	}
	return restoredSignInPage{response.Request.URL, response.StatusCode, body}, nil
}
