package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// censusStore is a JMAP account in the response shapes the pinned server
// returned for a disposable user on 2026-11-25. Like a restarted server, it
// reports the collection's last change of any kind when its calendars are
// listed, and the last calendar change in their change feed.
type censusStore struct {
	mailboxes, messages, calendars, identities, scripts int
	objects                                             []string // JSCalendar @type per calendar object
	vacation                                            bool
	mutate                                              func(method string, args, result object)
	answer                                              func(method string, args object) object // takes precedence where it answers
	methods                                             []string
}

func (s *censusStore) serve(t *testing.T) *mailboxClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/jmap/session" {
			_, _ = w.Write([]byte(`{"primaryAccounts":{"urn:ietf:params:jmap:mail":"company-account"},"accounts":{"company-account":{"isReadOnly":false}}}`))
			return
		}
		var body object
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "request", http.StatusBadRequest)
			return
		}
		call := body["methodCalls"].([]any)[0].([]any)
		method, args := call[0].(string), call[1].(map[string]any)
		s.methods = append(s.methods, method)
		using := body["using"].([]any)
		if len(using) != 2 || using[0] != "urn:ietf:params:jmap:core" || using[1] != mailboxMethods[method] {
			t.Errorf("%s did not declare exactly its capability", method)
		}
		ids := func(count int) []any {
			list := []any{}
			for i := range count {
				list = append(list, fmt.Sprintf("id%d", i))
			}
			return list
		}
		query := func(total int) object {
			ids := []any{}
			position, _ := args["position"].(float64)
			limit, _ := args["limit"].(float64)
			for i := int(position); i < total && i < int(position)+int(limit); i++ {
				ids = append(ids, fmt.Sprintf("id%d", i))
			}
			return object{"queryState": "q1", "canCalculateChanges": true, "position": position, "ids": ids, "total": float64(total)}
		}
		changes := func(live int) object {
			return object{"oldState": "n", "newState": "s1", "hasMoreChanges": false, "created": ids(live), "updated": []any{}, "destroyed": []any{}}
		}
		listed := func(wanted []any) object {
			list := []any{}
			for _, id := range wanted {
				list = append(list, object{"id": id})
			}
			return object{"state": "s9", "list": list, "notFound": []any{}}
		}
		var result object
		if s.answer != nil {
			result = s.answer(method, args)
		}
		switch {
		case result != nil:
		case method == "Mailbox/changes":
			result = changes(s.mailboxes)
		case method == "Mailbox/query":
			result = query(s.mailboxes)
		case method == "Email/query":
			result = query(s.messages)
		case method == "SieveScript/query":
			result = query(s.scripts)
		case method == "CalendarEvent/query":
			result = query(len(s.objects))
		case method == "Calendar/changes":
			result = changes(s.calendars)
		case method == "CalendarEvent/changes":
			result = changes(0)
		case method == "Identity/changes":
			result = changes(s.identities)
		case method == "Calendar/get":
			result = listed(ids(s.calendars))
		case method == "Identity/get":
			result = listed(args["ids"].([]any))
		case method == "CalendarEvent/get":
			list := []any{}
			for _, id := range args["ids"].([]any) {
				var index int
				_, _ = fmt.Sscanf(id.(string), "id%d", &index)
				list = append(list, object{"id": id, "@type": s.objects[index]})
			}
			result = object{"state": "q1", "list": list, "notFound": []any{}}
		case method == "VacationResponse/get":
			result = object{"state": "s1", "list": []any{}, "notFound": []any{"singleton"}}
			if s.vacation {
				result = object{"state": "s1", "list": []any{object{"id": "singleton"}}, "notFound": []any{}}
			}
		default:
			t.Errorf("census called %s", method)
			result = object{}
		}
		result["accountId"] = "company-account"
		if s.mutate != nil {
			s.mutate(method, args, result)
		}
		encoded, _ := json.Marshal(object{"methodResponses": []any{[]any{method, result, "proof"}}})
		_, _ = w.Write(encoded)
	}))
	t.Cleanup(server.Close)
	client, err := newMailboxClient(server.URL, "fixture-only")
	if err != nil {
		t.Fatal(err)
	}
	client.account = "company-account"
	return client
}

// creating names the reads that make the server store something in a collection
// that holds nothing, or, for identities, in one that is out of date.
var creating = []string{"Calendar/get", "CalendarEvent/get", "CalendarEvent/query", "Identity/get"}

// An untouched collection, and one whose last entry was deleted, count as empty
// without a read that could fill them.
func TestCensusNeverListsACollectionThatHoldsNothing(t *testing.T) {
	for name, empty := range map[string]func(object){
		"untouched": func(feed object) { feed["newState"], feed["created"] = "n", []any{} },
		"emptied":   func(feed object) { feed["created"], feed["destroyed"] = []any{}, []any{"id0"} },
	} {
		t.Run(name, func(t *testing.T) {
			store := censusFixture()
			store.mutate = func(method string, _, result object) {
				if strings.HasSuffix(method, "/changes") && method != "Mailbox/changes" {
					empty(result)
				}
			}
			client := store.serve(t)
			client.disposable = true
			census, err := client.census(context.Background())
			if err != nil || census.calendars != 0 || census.events != 0 || census.identities != 0 {
				t.Fatalf("an empty collection did not remain empty: %v", err)
			}
			for _, method := range store.methods {
				if slices.Contains(creating, method) {
					t.Fatalf("census could initialize an empty collection through %s", method)
				}
			}
		})
	}
}

// A first mailbox query creates an account's folders.
func TestCensusRefusesAnUnusedAccountWithoutQueryingIt(t *testing.T) {
	store := censusFixture()
	store.mutate = func(method string, _, result object) {
		if method == "Mailbox/changes" {
			result["newState"], result["created"] = "n", []any{}
		}
	}
	_, err := store.serve(t).census(context.Background())
	if refusedPart(err) != "mailboxes" || !slices.Equal(store.methods, []string{"Mailbox/changes"}) {
		t.Fatalf("an unused account was queried through %v: %v", store.methods, err)
	}
}

// Listing identities can store new ones and drop old ones, so the serving
// account is counted from its feed alone. The restored copy reads each one back.
func TestCensusReadsIdentitiesBackFromADisposableCopyOnly(t *testing.T) {
	store := censusFixture()
	census, err := store.serve(t).census(context.Background())
	if err != nil || census.identities != 1 || slices.Contains(store.methods, "Identity/get") {
		t.Fatalf("the serving account's identities were listed or miscounted: %+v, %v", census, err)
	}
	for name, test := range map[string]struct {
		mutate func(object)
		part   string
	}{
		"every identity":     {func(object) {}, ""},
		"missing identity":   {func(result object) { result["list"], result["notFound"] = []any{}, []any{"id0"} }, "identities"},
		"short answer":       {func(result object) { result["list"] = []any{} }, "identities"},
		"unreported missing": {func(result object) { delete(result, "notFound") }, "identities"},
	} {
		t.Run(name, func(t *testing.T) {
			store := censusFixture()
			store.mutate = func(method string, _, result object) {
				if method == "Identity/get" {
					test.mutate(result)
				}
			}
			client := store.serve(t)
			client.disposable = true
			census, err := client.census(context.Background())
			if refusedPart(err) != test.part || (err == nil && census.identities != 1) || !slices.Contains(store.methods, "Identity/get") {
				t.Fatalf("restored identities: %+v, %v", census, err)
			}
		})
	}
}

// refusedPart is the part a census refused, or empty when it did not refuse.
func refusedPart(err error) string {
	var refusal censusRefusal
	if errors.As(err, &refusal) {
		return refusal.part
	}
	if err != nil {
		return "unnamed"
	}
	return ""
}

func TestCensusChecksInitializedEventsAfterLastCalendarRemoved(t *testing.T) {
	for _, test := range []struct {
		name      string
		liveField string
	}{
		{name: "empty after deletion"},
		{name: "created item without calendar", liveField: "created"},
		{name: "updated item without calendar", liveField: "updated"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := censusFixture()
			store.calendars = 0
			store.objects = nil
			store.mutate = func(method string, _, result object) {
				if method == "CalendarEvent/changes" {
					result["destroyed"] = []any{"deleted-item"}
					if test.liveField != "" {
						result[test.liveField] = []any{"surviving-item"}
					}
				}
			}
			census, err := store.serve(t).census(context.Background())
			for _, method := range store.methods {
				if slices.Contains(creating, method) {
					t.Fatalf("%s can initialize a default calendar", method)
				}
			}
			if test.liveField == "" {
				if err != nil || census.calendars != 0 || census.events != 0 || census.tasks != 0 {
					t.Fatalf("census of an initialized empty event collection: %+v, %v", census, err)
				}
				return
			}
			if refusedPart(err) != "calendar-objects" || !strings.Contains(err.Error(), "census-calendar-objects-without-calendar") {
				t.Fatalf("orphaned calendar content did not fail the census: %v", err)
			}
		})
	}
}

// The feed is read before and after the listing. A change between the two, by
// another app or by the listing itself, refuses the collection.
func TestCensusRefusesACalendarChangedWhileItIsListed(t *testing.T) {
	for name, change := range map[string]func(feed object){
		"unchanged": func(object) {},
		"created":   func(feed object) { feed["newState"], feed["created"] = "s2", []any{"id0", "id1", "id2"} },
		"updated":   func(feed object) { feed["newState"], feed["updated"] = "s2", []any{"id0"} },
		"withheld":  func(feed object) { feed["accountId"] = "another-account" },
	} {
		t.Run(name, func(t *testing.T) {
			store := censusFixture()
			listed := false
			store.mutate = func(method string, _, result object) {
				listed = listed || method == "Calendar/get"
				if listed && method == "Calendar/changes" {
					change(result)
				}
			}
			want := "calendars"
			if name == "unchanged" {
				want = ""
			}
			if _, err := store.serve(t).census(context.Background()); refusedPart(err) != want {
				t.Fatalf("census of a %s calendar collection: %v", name, err)
			}
		})
	}
}

func TestCensusRechecksAnEmptyCalendarEventQuery(t *testing.T) {
	store := censusFixture()
	store.objects = nil
	queries := 0
	store.mutate = func(method string, _, result object) {
		if method != "CalendarEvent/query" {
			return
		}
		queries++
		if queries > 1 {
			result["queryState"] = "q2"
		}
	}
	if _, err := store.serve(t).census(context.Background()); err == nil || queries != 2 {
		t.Fatal("the empty calendar event query was accepted after a state change")
	}
}

func censusFixture() *censusStore {
	objects := make([]string, 300)
	for i := range objects {
		objects[i] = "Event"
		if i%7 == 0 {
			objects[i] = "Task"
		}
	}
	return &censusStore{mailboxes: 9, messages: 1234, calendars: 2, identities: 1, scripts: 1, objects: objects, vacation: true}
}

func TestCensusCountsEveryCategoryByIdentityOnly(t *testing.T) {
	store := censusFixture()
	census, err := store.serve(t).census(context.Background())
	if err != nil {
		t.Fatalf("census failed: %v", err)
	}
	if census != (storeCensus{mailboxes: 9, messages: 1234, calendars: 2, events: 257, tasks: 43, identities: 1, sieveScripts: 1, vacation: true}) {
		t.Fatalf("census miscounted: %+v", census)
	}
	pages := 0
	for _, method := range store.methods {
		if strings.HasSuffix(method, "/set") || strings.HasSuffix(method, "/import") {
			t.Fatalf("census wrote through %s", method)
		}
		if method == "CalendarEvent/get" {
			pages++
		}
	}
	if pages != 2 {
		t.Fatalf("300 calendar objects were read in %d pages, want 2", pages)
	}
}

func TestCensusRefusesIncompleteOrUnknownAnswers(t *testing.T) {
	for name, mutate := range map[string]func(string, object, object){
		"unknown-calendar-type": func(method string, _, result object) {
			if method == "CalendarEvent/get" {
				items(result, "list")[0]["@type"] = "Group"
			}
		},
		"short-calendar-page": func(method string, _, result object) {
			if method == "CalendarEvent/get" {
				result["list"] = result["list"].([]any)[1:]
			}
		},
		"duplicate-calendar-object": func(method string, _, result object) {
			if method == "CalendarEvent/get" {
				list := result["list"].([]any)
				list[1] = list[0]
			}
		},
		"calendar-object-not-found": func(method string, _, result object) {
			if method == "CalendarEvent/get" {
				result["notFound"] = []any{"id0"}
			}
		},
		"calendar-last-get-state-changed": func(method string, args, result object) {
			if method == "CalendarEvent/get" && args["ids"].([]any)[0] == "id256" {
				result["state"] = "q2"
			}
		},
		"query-changed-between-pages": func(method string, args, result object) {
			if method == "CalendarEvent/query" && args["position"] != float64(0) {
				result["queryState"] = "q2"
			}
		},
		"total-changed-between-pages": func(method string, args, result object) {
			if method == "CalendarEvent/query" && args["position"] != float64(0) {
				result["total"] = float64(301)
			}
		},
		"missing-total":      func(_ string, _, result object) { delete(result, "total") },
		"fractional-total":   func(_ string, _, result object) { result["total"] = 1.5 },
		"negative-total":     func(_ string, _, result object) { result["total"] = float64(-1) },
		"missing-list-state": func(_ string, _, result object) { delete(result, "state") },
		"listed-not-found": func(method string, _, result object) {
			if method == "Calendar/get" {
				result["notFound"] = []any{"id9"}
			}
		},
		"incomplete-identity-state": func(method string, _, result object) {
			if method == "Identity/changes" {
				result["hasMoreChanges"] = true
			}
		},
		"missing-vacation": func(method string, _, result object) {
			if method == "VacationResponse/get" {
				result["list"] = []any{}
			}
		},
		"foreign-account": func(method string, _, result object) {
			if method == "SieveScript/query" {
				result["accountId"] = "another-account"
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := censusFixture()
			store.mutate = mutate
			if _, err := store.serve(t).census(context.Background()); refusedPart(err) == "" || refusedPart(err) == "unnamed" {
				t.Fatalf("an incomplete or unknown census answer was accepted or its part was not named: %v", err)
			}
		})
	}
}

func TestCensusVerdictsBindTheRestoreToTheSource(t *testing.T) {
	source := storeCensus{mailboxes: 9, messages: 1234, calendars: 2, events: 257, tasks: 43, identities: 1, sieveScripts: 1, vacation: true}
	verdicts, err := censusVerdicts(source, source, source)
	if err != nil {
		t.Fatalf("an equal restore was refused: %v", err)
	}
	for _, category := range []string{"messages", "mailboxes", "calendars", "tasks", "settings"} {
		if verdicts[category] != "VERIFIED" {
			t.Fatalf("%s was not verified", category)
		}
	}
	empty := source
	empty.tasks = 0
	if verdicts, err = censusVerdicts(empty, empty, empty); err != nil || verdicts["tasks"] != "EMPTY" {
		t.Fatal("an account without tasks was not reported as empty")
	}
	arrived := source
	arrived.messages += 2
	between := source
	between.messages++
	for _, restored := range []storeCensus{source, between, arrived} {
		if _, err = censusVerdicts(source, arrived, restored); err != nil {
			t.Fatal("a restore taken while mail arrived was refused")
		}
	}
	for name, change := range map[string]func(*storeCensus){
		"lost-message":    func(s *storeCensus) { s.messages-- },
		"extra-message":   func(s *storeCensus) { s.messages++ },
		"lost-mailbox":    func(s *storeCensus) { s.mailboxes-- },
		"lost-calendar":   func(s *storeCensus) { s.calendars-- },
		"lost-event":      func(s *storeCensus) { s.events-- },
		"lost-task":       func(s *storeCensus) { s.tasks-- },
		"lost-identity":   func(s *storeCensus) { s.identities-- },
		"lost-filter":     func(s *storeCensus) { s.sieveScripts-- },
		"lost-vacation":   func(s *storeCensus) { s.vacation = false },
		"event-as-a-task": func(s *storeCensus) { s.events--; s.tasks++ },
	} {
		t.Run(name, func(t *testing.T) {
			restored := source
			change(&restored)
			if _, err := censusVerdicts(source, source, restored); err == nil {
				t.Fatal("a restore that differs from an unchanged source was accepted")
			}
		})
	}
	if _, err = censusVerdicts(source, arrived, storeCensus{mailboxes: 9, messages: 1237, calendars: 2, events: 257, tasks: 43, identities: 1, sieveScripts: 1, vacation: true}); err == nil {
		t.Fatal("a restore outside the source's two readings was accepted")
	}
	noMarker := storeCensus{calendars: 1, identities: 1, vacation: true}
	if _, err = censusVerdicts(noMarker, noMarker, noMarker); err == nil {
		t.Fatal("a store without the diagnostic message and mailbox was verified")
	}
}

func TestReceiptRequiresTheRestoredCensus(t *testing.T) {
	if _, err := recoveryReceipt(nil); err == nil {
		t.Fatal("a pass receipt was issued without the restored census")
	}
	verdicts := map[string]string{"messages": "VERIFIED", "mailboxes": "VERIFIED", "calendars": "VERIFIED", "tasks": "EMPTY", "settings": "VERIFIED"}
	receipt, err := recoveryReceipt(verdicts)
	if err != nil || receipt != "EMAIL_DATA_RECOVERY=PASS messages=VERIFIED mailboxes=VERIFIED calendars=VERIFIED tasks=EMPTY settings=VERIFIED storage=ENCRYPTED source=RETAINED restore_cleanup=VERIFIED backup=RETAINED_24H" {
		t.Fatalf("unexpected receipt %q: %v", receipt, err)
	}
	for _, change := range []struct{ category, verdict string }{{"messages", "EMPTY"}, {"mailboxes", "EMPTY"}, {"settings", "EMPTY"}, {"calendars", "1234"}, {"tasks", ""}, {"extra", "VERIFIED"}} {
		changed := map[string]string{}
		for k, v := range verdicts {
			changed[k] = v
		}
		changed[change.category] = change.verdict
		if _, err := recoveryReceipt(changed); err == nil {
			t.Fatalf("receipt accepted %s=%q", change.category, change.verdict)
		}
	}
}
