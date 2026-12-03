package bohrium

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"testing"
)

func TestAdaptSciXSearchCountPreservesDesktopOptions(t *testing.T) {
	input := SciXSearchRequest{Query: " quantum ", Type: "web", Location: "global", Site: "Nature.COM", Recency: "oneMonth", Limit: 3}
	for count := 1; count <= 50; count++ {
		got, err := AdaptSciXSearchCount(input, count)
		if err != nil {
			t.Fatalf("count=%d: %v", count, err)
		}
		want := SciXSearchRequest{Query: "quantum", Type: "web", Location: "global", Site: "nature.com", Recency: "oneMonth", Limit: count}
		if want.Limit > 10 {
			want.Limit = 10
		}
		if got != want {
			t.Fatalf("count=%d: request=%+v want=%+v", count, got, want)
		}
	}
	for _, count := range []int{-1, 0, 51} {
		_, err := AdaptSciXSearchCount(input, count)
		var searchErr *SciXSearchError
		if !errors.As(err, &searchErr) || searchErr.StatusCode != http.StatusBadRequest || !searchErr.Terminal {
			t.Errorf("count=%d: error=%v", count, err)
		}
	}
	if _, err := AdaptSciXSearchCount(SciXSearchRequest{Query: "q", Recency: "today"}, 50); err == nil {
		t.Error("adapter accepted an unsupported desktop option")
	}
	if input.Limit != 3 || input.Query != " quantum " || input.Site != "Nature.COM" {
		t.Errorf("adapter mutated caller input: %+v", input)
	}
}

func TestSciXSearchAdaptedLargeCountKeepsDesktopWireContract(t *testing.T) {
	for _, location := range []string{"cn", "global"} {
		t.Run(location, func(t *testing.T) {
			calls := 0
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				assertSearchHeaders(t, r)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				path := "/bohrapi/v1/sigma-search/api/v1/scix/search/serper/search"
				want := map[string]any{"q": "quantum", "num": float64(10)}
				listKey := "organic"
				if location == "cn" {
					path = "/bohrapi/v1/sigma-search/api/v1/scix/search/glm/api/paas/v4/web_search"
					want = map[string]any{"search_query": "quantum", "search_engine": "search_pro_sogou", "search_intent": false, "content_size": "medium", "count": float64(10), "search_recency_filter": "noLimit"}
					listKey = "search_result"
				}
				if r.URL.Path != path || r.URL.RawQuery != "" || !reflect.DeepEqual(body, want) {
					t.Errorf("route=%s body=%#v want=%#v", r.URL, body, want)
				}
				items := make([]map[string]string, 12)
				for i := range items {
					items[i] = map[string]string{"link": fmt.Sprintf("https://example.org/%d", i), "title": fmt.Sprint(i)}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{listKey: items})
			})
			req, err := AdaptSciXSearchCount(SciXSearchRequest{Query: "quantum", Location: location}, 50)
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.DoSciXSearch(context.Background(), req, searchExecution(client), "")
			if err != nil || calls != 1 || len(result.Sources) != 10 {
				t.Fatalf("calls=%d result=%+v error=%v", calls, result, err)
			}
		})
	}
}

func TestSciXSearchHTTPRetryClassification(t *testing.T) {
	for status := 200; status <= 600; status++ {
		response := &http.Response{StatusCode: status, Header: make(http.Header)}
		response.Header.Set("x-search-upstream", "1")
		err := sciXSearchHTTPError(response, nil)
		want := status == 408 || status == 429 || status >= 500 && status <= 599
		if err.Retryable != want || err.Terminal {
			t.Errorf("status=%d retryable=%t terminal=%t wantRetryable=%t", status, err.Retryable, err.Terminal, want)
		}
		for _, detail := range []map[string]any{{"retryable": false}, {"code": "1113"}, {"code": float64(1113)}} {
			err := sciXSearchHTTPError(response, map[string]any{"error": detail})
			if err.Retryable {
				t.Errorf("status=%d ignored no-retry detail=%v", status, detail)
			}
		}
	}
}

func TestSciXSearchRetriesServerErrorsAndStopsPermanentClientErrors(t *testing.T) {
	for _, status := range []int{400, 404, 422, 451, 501, 599} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls := 0
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				assertSearchHeaders(t, r)
				w.Header().Set("x-search-upstream", "1")
				w.Header().Set("x-service-call-id", fmt.Sprintf("service-%d", calls))
				if calls == 1 {
					w.WriteHeader(status)
					if status == 599 {
						_, _ = io.WriteString(w, "temporary upstream failure")
					} else {
						_, _ = io.WriteString(w, `{"error":{"code":"provider_failure"}}`)
					}
					return
				}
				_, _ = io.WriteString(w, `{"organic":[]}`)
			})
			result, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "q", Location: "global"}, searchExecution(client), "")
			if status >= 500 {
				if err != nil || calls != 2 || !reflect.DeepEqual(result.ServiceCallIDs, []string{"service-1", "service-2"}) {
					t.Fatalf("calls=%d result=%+v error=%v", calls, result, err)
				}
			} else {
				var searchErr *SciXSearchError
				if !errors.As(err, &searchErr) || searchErr.StatusCode != status || searchErr.Retryable || calls != 1 {
					t.Fatalf("calls=%d result=%+v error=%v", calls, result, err)
				}
			}
		})
	}
}
