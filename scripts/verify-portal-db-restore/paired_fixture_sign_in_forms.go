package main

// cspell:words Dgqd loginname ZITADEL

import (
	"bytes"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

type restoredSignInStage struct {
	path, method, field, element string
}

var (
	restoredSignInName           = restoredSignInStage{"/ui/login/loginname", http.MethodPost, "loginName", "input"}
	restoredSignInPassword       = restoredSignInStage{"/ui/login/password", http.MethodPost, "password", "input"}
	restoredSignInSkipEnrollment = restoredSignInStage{"/ui/login/mfa/prompt", http.MethodPost, "skip", "button"}
	restoredSignInContinue       = restoredSignInStage{"/oauth/v2/authorize/callback", http.MethodGet, "redirect-button", "button"}
)

type restoredSignInPage struct {
	href   *url.URL
	status int
	body   []byte
}

type restoredSignInForm struct {
	action *url.URL
	method string
	values url.Values
	node   *html.Node
}

func (page restoredSignInPage) form(provider string, stage restoredSignInStage) (restoredSignInForm, error) {
	if page.status != http.StatusOK || !restoredSignInOrigin(page.href, provider) {
		return restoredSignInForm{}, errRefused
	}
	document, err := html.Parse(bytes.NewReader(page.body))
	if err != nil {
		return restoredSignInForm{}, errRefused
	}
	var selected restoredSignInForm
	for node := range document.Descendants() {
		if node.Type != html.ElementNode || node.Data != "form" || !restoredSignInHasControl(node, stage) {
			continue
		}
		actionAttribute := restoredSignInAttribute(node, "action")
		action, err := page.href.Parse(actionAttribute)
		method := strings.ToUpper(restoredSignInAttribute(node, "method"))
		if selected.node != nil || actionAttribute == "" || err != nil || !restoredSignInOrigin(action, provider) ||
			action.Path != stage.path || action.RawPath != "" || action.RawQuery != "" ||
			action.ForceQuery || action.Fragment != "" || method != stage.method {
			return restoredSignInForm{}, errRefused
		}
		fields, err := restoredSignInFormValues(node, stage)
		if err != nil {
			return restoredSignInForm{}, err
		}
		selected = restoredSignInForm{action, method, fields, node}
	}
	if selected.node == nil {
		return restoredSignInForm{}, errRefused
	}
	return selected, nil
}

func restoredSignInOrigin(href *url.URL, origin string) bool {
	return href != nil && href.Scheme == "https" && href.Host != "" && href.User == nil &&
		href.Opaque == "" && "https://"+href.Host == origin
}

func restoredSignInHasControl(form *html.Node, stage restoredSignInStage) bool {
	for node := range form.Descendants() {
		if node.Type != html.ElementNode || node.Data != stage.element {
			continue
		}
		switch stage {
		case restoredSignInContinue:
			if restoredSignInAttribute(node, "id") == stage.field {
				return true
			}
		case restoredSignInSkipEnrollment:
			if restoredSignInAttribute(node, "name") == stage.field && restoredSignInAttribute(node, "value") == "true" {
				return true
			}
		case restoredSignInPassword:
			if restoredSignInAttribute(node, "name") == stage.field &&
				strings.EqualFold(restoredSignInAttribute(node, "type"), "password") {
				return true
			}
		default:
			if restoredSignInAttribute(node, "name") == stage.field {
				return true
			}
		}
	}
	return false
}

func restoredSignInFormValues(form *html.Node, stage restoredSignInStage) (url.Values, error) {
	const requestID, csrfToken = "authRequestID", "gorilla.csrf.Token"
	values := make(url.Values)
	for node := range form.Descendants() {
		if node.Type != html.ElementNode || node.Data != "input" {
			continue
		}
		name := restoredSignInAttribute(node, "name")
		hidden := strings.EqualFold(restoredSignInAttribute(node, "type"), "hidden")
		switch stage {
		case restoredSignInContinue:
			if !hidden || name != "id" {
				continue
			}
		case restoredSignInPassword:
			boundHiddenField := hidden && (name == requestID || name == csrfToken)
			if name != "loginName" && !boundHiddenField {
				continue
			}
		default:
			if !hidden || name != requestID && name != csrfToken {
				continue
			}
		}
		if values.Has(name) {
			return nil, errRefused
		}
		values.Set(name, restoredSignInAttribute(node, "value"))
	}
	if stage == restoredSignInContinue {
		if values.Get("id") == "" {
			return nil, errRefused
		}
	} else if values.Get(requestID) == "" || values.Get(csrfToken) == "" {
		return nil, errRefused
	}
	return values, nil
}

func (page restoredSignInPage) accountMissing(provider, requestID string) bool {
	form, err := page.form(provider, restoredSignInName)
	if err != nil || requestID == "" || page.href.Path != restoredSignInName.path ||
		form.values.Get("authRequestID") != requestID {
		return false
	}
	for node := range form.node.Descendants() {
		// The pinned ZITADEL Login V1 reports this when the login name has no unique user.
		const userLookupNotFound = "QUERY-Dgqd2"
		if node.Type != html.ElementNode || node.Data != "div" ||
			restoredSignInAttribute(node, "title") != userLookupNotFound || !restoredSignInHasClass(node, "lgn-error") {
			continue
		}
		for child := range node.Descendants() {
			if child.Type == html.ElementNode && child.Data == "p" &&
				restoredSignInHasClass(child, "lgn-error-message") &&
				child.FirstChild != nil && child.FirstChild.Type == html.TextNode &&
				strings.TrimSpace(child.FirstChild.Data) == "User could not be found" {
				return true
			}
		}
	}
	return false
}

func restoredSignInAttribute(node *html.Node, name string) string {
	for _, attribute := range node.Attr {
		if attribute.Key == name && attribute.Namespace == "" {
			return attribute.Val
		}
	}
	return ""
}

func restoredSignInHasClass(node *html.Node, name string) bool {
	for _, class := range strings.Fields(restoredSignInAttribute(node, "class")) {
		if class == name {
			return true
		}
	}
	return false
}
