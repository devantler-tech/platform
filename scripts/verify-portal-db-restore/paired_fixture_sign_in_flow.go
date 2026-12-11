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
	if err != nil || flow.verifyControl(ctx, control, start, password) != nil {
		return refusal{"fixture-control-user-sign-in"}
	}
	return nil
}

func (flow restoredSignInFlow) newSession(transport http.RoundTripper) (*http.Client, error) {
	jar, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		return nil, refusal{"fixture-sign-in-cookie-jar"}
	}
	return &http.Client{Transport: transport, Jar: jar, CheckRedirect: flow.follow, Timeout: 15 * time.Second}, nil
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
		return errRefused
	}
	form.values.Set("password", password)
	page, err := flow.submit(ctx, session, flow.provider, form)
	if err != nil {
		return err
	}
	if form, err := page.form(flow.provider, restoredSignInSkipEnrollment); err == nil {
		if form.values.Get("authRequestID") != start.requestID {
			return errRefused
		}
		form.values.Set("skip", "true")
		page, err = flow.submit(ctx, session, flow.provider, form)
		if err != nil {
			return err
		}
	}
	if form, err := page.form(flow.provider, restoredSignInContinue); err == nil {
		if form.values.Get("id") != start.requestID {
			return errRefused
		}
		page, err = flow.submit(ctx, session, flow.provider, form)
		if err != nil {
			return err
		}
	}
	if !restoredSignInOrigin(page.href, flow.portal) || page.status != http.StatusOK {
		return errRefused
	}
	workspaces, err := flow.get(ctx, session, "/workspaces?lang=en")
	if err != nil {
		return errRefused
	}
	workspace, err := workspaces.sharedWorkspaceForm(flow.portal)
	if err != nil {
		return errRefused
	}
	home, err := flow.submit(ctx, session, flow.portal, workspace)
	if err != nil || !home.isSharedWorkspaceHome(flow.portal) {
		return errRefused
	}
	operator, err := flow.get(ctx, session, "/operator/customers?lang=en")
	if err != nil || !restoredSignInOrigin(operator.href, flow.portal) ||
		operator.href.Path != "/operator/customers" || operator.status != http.StatusForbidden {
		return errRefused
	}
	return nil
}

func (page restoredSignInPage) sharedWorkspaceForm(portal string) (restoredSignInForm, error) {
	const actionPath = "/workspaces/open?lang=en"
	if page.status != http.StatusOK || !restoredSignInOrigin(page.href, portal) || page.href.Path != "/workspaces" {
		return restoredSignInForm{}, errRefused
	}
	document, err := html.Parse(bytes.NewReader(page.body))
	if err != nil {
		return restoredSignInForm{}, errRefused
	}
	var selected *html.Node
	for node := range document.Descendants() {
		if node.Type != html.ElementNode || node.Data != "input" || restoredSignInAttribute(node, "name") != "workspace" {
			continue
		}
		if selected != nil || restoredSignInAttribute(node, "type") != "hidden" || restoredSignInAttribute(node, "value") != "fictional-shared" {
			return restoredSignInForm{}, errRefused
		}
		form := node.Parent
		if form == nil || form.Type != html.ElementNode || form.Data != "form" ||
			strings.ToUpper(restoredSignInAttribute(form, "method")) != http.MethodPost ||
			restoredSignInAttribute(form, "action") != actionPath {
			return restoredSignInForm{}, errRefused
		}
		selected = form
	}
	if selected == nil {
		return restoredSignInForm{}, errRefused
	}
	var csrf string
	for node := range selected.Descendants() {
		if node.Type != html.ElementNode || node.Data != "input" || restoredSignInAttribute(node, "name") != "csrf_token" {
			continue
		}
		value := restoredSignInAttribute(node, "value")
		if csrf != "" || restoredSignInAttribute(node, "type") != "hidden" || value == "" {
			return restoredSignInForm{}, errRefused
		}
		csrf = value
	}
	action, err := page.href.Parse(actionPath)
	if err != nil || csrf == "" {
		return restoredSignInForm{}, errRefused
	}
	return restoredSignInForm{action, http.MethodPost, url.Values{"workspace": {"fictional-shared"}, "csrf_token": {csrf}}, selected}, nil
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
