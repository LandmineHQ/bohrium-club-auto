package bohrium

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"bohrium-club-auto/internal/store"
)

func searchExecution(client *Client) string {
	return client.BuildSciXExecutionHeader(SciXExecOptions{
		SessionID: protocolSessionID, RootSessionID: protocolSessionID,
		RunID: protocolRunID, RootRunID: protocolRunID, ToolCallID: "search_tool_1",
	})
}

func assertSearchHeaders(t *testing.T, r *http.Request) {
	t.Helper()
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer offline-token" {
		t.Errorf("search method or account authorization mismatch")
	}
	for _, name := range []string{"User-Agent", "Sec-CH-UA", "Sec-CH-UA-Mobile", "Sec-CH-UA-Platform", "Accept-Language", "x-scix-execution", "x-scix-runtime", "traceparent", "X-Brain-Service-Key"} {
		if r.Header.Get(name) != "" {
			t.Errorf("unproven header %s was emitted", name)
		}
	}
	raw, err := base64.RawURLEncoding.DecodeString(r.Header.Get("x-scix-service-execution"))
	if err != nil {
		t.Error(err)
	}
	var exec map[string]string
	if json.Unmarshal(raw, &exec) != nil || len(exec) != 5 || exec["sessionId"] != protocolSessionID || exec["rootSessionId"] != protocolSessionID || exec["runId"] != protocolRunID || exec["rootRunId"] != protocolRunID || exec["toolCallId"] != "search_tool_1" {
		t.Errorf("service execution = %s", raw)
	}
}

func TestSciXSearchGLMContractAndSourceFiltering(t *testing.T) {
	calls := 0
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		assertSearchHeaders(t, r)
		if r.URL.Path != "/bohrapi/v1/sigma-search/api/v1/scix/search/glm/api/paas/v4/web_search" || r.URL.RawQuery != "" {
			t.Errorf("search URL = %s", r.URL)
		}
		var got map[string]any
		_ = json.NewDecoder(r.Body).Decode(&got)
		want := map[string]any{"search_query": "quantum", "search_engine": "search_pro_sogou", "search_intent": false, "content_size": "medium", "count": float64(10), "search_recency_filter": "oneWeek", "search_domain_filter": "nature.com"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("GLM body = %#v", got)
		}
		w.Header().Set("x-request-id", "request-glm")
		w.Header().Set("x-service-call-id", "service-glm")
		_, _ = io.WriteString(w, `{"search_result":[{"link":"javascript:alert(1)","title":"discard"},{"link":"https://nature.com/one","title":"Paper","content":"snippet","publish_date":"2026-11-26","icon":"https://nature.com/icon.png"},{"link":"https://nature.com/one","title":"duplicate"},{"link":"https://evilnature.com/","title":"outside domain"},{"link":"https://www.nature.com/two","title":"Second"}]}`)
	})
	result, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "quantum", Site: "nature.com", Recency: "oneWeek", Limit: 2}, searchExecution(client), NewTraceparent())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || result.Service != "glm" || result.RequestID != "request-glm" || !reflect.DeepEqual(result.ServiceCallIDs, []string{"service-glm"}) || len(result.Sources) != 2 {
		t.Fatalf("calls=%d result=%+v", calls, result)
	}
	if result.Sources[0].Title != "Paper" || result.Sources[0].Excerpt != "snippet" || result.Sources[0].PublicationDate != "2026-11-26" || result.Sources[1].URL != "https://www.nature.com/two" {
		t.Fatalf("sources=%+v", result.Sources)
	}
}

func TestSciXSearchProviderFallbackAndGlobal(t *testing.T) {
	for _, location := range []string{"cn", "global"} {
		t.Run(location, func(t *testing.T) {
			var paths []string
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				assertSearchHeaders(t, r)
				paths = append(paths, r.URL.Path)
				if strings.Contains(r.URL.Path, "/glm/") {
					w.Header().Set("x-service-call-id", "failed-glm")
					w.Header().Set("x-search-upstream", "1")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"code":"provider_rejected","retryable":false}}`)
					return
				}
				if r.URL.Path != "/bohrapi/v1/sigma-search/api/v1/scix/search/serper/search" {
					t.Errorf("unexpected URL %s", r.URL)
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["q"] != "(quantum) site:arxiv.org" || body["tbs"] != "qdr:y" || body["num"] != float64(3) {
					t.Errorf("Serper body=%v", body)
				}
				if location == "cn" && (body["gl"] != "cn" || body["hl"] != "zh-cn") || location == "global" && (body["gl"] != nil || body["hl"] != nil) {
					t.Errorf("Serper location=%v", body)
				}
				w.Header().Set("x-service-call-id", "service-serper")
				_, _ = io.WriteString(w, `{"organic":[{"link":"https://arxiv.org/abs/one","title":"Source","snippet":"Found","date":"Nov 26, 2026"}]}`)
			})
			result, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "quantum", Location: location, Limit: 3, Site: "arxiv.org", Recency: "oneYear"}, searchExecution(client), "")
			if err != nil || result.Service != "serper" || len(result.Sources) != 1 || result.Sources[0].PublicationDate != "2026-11-26" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if location == "cn" && (len(paths) != 2 || !reflect.DeepEqual(result.ServiceCallIDs, []string{"failed-glm", "service-serper"})) || location == "global" && len(paths) != 1 {
				t.Errorf("paths=%v result=%+v", paths, result)
			}
		})
	}
}

func TestSciXSearchPaperContractAndExaFallback(t *testing.T) {
	for _, language := range []string{"en", "zh"} {
		t.Run(language, func(t *testing.T) {
			calls := 0
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				assertSearchHeaders(t, r)
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				wantPath := "/bohrapi/v1/sigma-search/api/v1/scix/search/bohrium/rag/pass/keyword"
				if language == "zh" {
					wantPath = "/bohrapi/v1/sigma-search/api/v1/scix/search/bohrium/articlerag/pass/keyword"
				}
				if calls == 1 {
					if r.URL.Path != wantPath || body["question"] != "catalyst" || body["pageSize"] != float64(5) || body["rerank"] != float64(1) || body["accessKey"] != nil || body["digester"] != nil {
						t.Errorf("paper route/body=%s %#v", r.URL, body)
					}
					if language == "zh" {
						if body["type"] != float64(3) || body["classify"] != float64(0) || body["unPublicationIds"] != nil {
							t.Errorf("Chinese paper body=%v", body)
						}
						_, _ = io.WriteString(w, `{"code":200,"data":[{"paperId":"paper1","publicationId":1000123,"zhName":"文献","seoTitle":"Paper One","zhAbstract":"摘要","publicationZhName":"期刊","coverDateStart":"2026-11-26","doi":"10.1234/test","authors":[{"name":"张三"},"李四","李四"]}]}`)
						return
					}
					if body["type"] != float64(5) || !reflect.DeepEqual(body["unPublicationIds"], []any{float64(2000000)}) {
						t.Errorf("English paper body=%v", body)
					}
					// A non-gateway provider failure permits the English Exa fallback.
					w.Header().Set("x-search-upstream", "1")
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"error":{"code":"missing"}}`)
					return
				}
				if r.URL.Path != "/bohrapi/v1/sigma-search/api/v1/scix/search/exa/search" || body["type"] != "auto" || body["category"] != "publication" || body["query"] != "catalyst" || body["numResults"] != float64(5) {
					t.Errorf("Exa route/body=%s %#v", r.URL, body)
				}
				_, _ = io.WriteString(w, `{"results":[{"url":"https://arxiv.org/abs/a","title":"Exa paper","highlights":["one","two"],"entities":[{"type":"publication","properties":{"authors":["Alice"],"doi":"10.1234/exa","journal":"Journal","date":"2026-11-26"}}]}]}`)
			})
			result, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "catalyst", Type: "paper", Location: language}, searchExecution(client), "")
			if err != nil || len(result.Sources) != 1 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if language == "zh" {
				if calls != 1 || result.Sources[0].Paper == nil || result.Sources[0].Paper.JournalLanguage != "chinese" || !strings.HasSuffix(result.Sources[0].URL, "/paper1-1000123?langType=zh") || len(result.Sources[0].Authors) != 2 {
					t.Fatalf("Chinese paper=%+v", result.Sources[0])
				}
			} else if calls != 2 || result.Sources[0].DOI != "10.1234/exa" || result.Sources[0].Excerpt != "one\n\ntwo" || result.Service != "exa" {
				t.Fatalf("English result=%+v", result)
			}
		})
	}
}

func TestSciXSearchRejectsInvalidArgumentsBeforeNetwork(t *testing.T) {
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("invalid input reached network") })
	cases := []SciXSearchRequest{
		{}, {Query: "q", Type: "unknown"}, {Query: "q", Location: "en"},
		{Query: "q", Limit: 11}, {Query: "q", Limit: 50}, {Query: "q", Limit: -1}, {Query: strings.Repeat("汉", 201)},
		{Query: "q", Site: "https://evil.example"}, {Query: "q", Site: "example.org/path"},
		{Query: "q", Site: "user@example.org"}, {Query: "q", Site: "example.org?x=y"},
		{Query: "q", Recency: "today"}, {Query: "q", Type: "paper", Location: "global"},
		{Query: "q", Type: "paper", Site: "nature.com"}, {Query: "q", Type: "paper", Recency: "oneDay"},
	}
	for _, input := range cases {
		_, err := client.DoSciXSearch(context.Background(), input, searchExecution(client), "")
		var searchErr *SciXSearchError
		if !errors.As(err, &searchErr) || searchErr.StatusCode != 400 || !searchErr.Terminal {
			t.Errorf("input=%+v error=%v", input, err)
		}
	}
	if _, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "q"}, "invalid", ""); err == nil {
		t.Error("invalid service execution was accepted")
	}
}

func TestSciXSearchGatewayErrorsDoNotFallback(t *testing.T) {
	for _, status := range []int{401, 402, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			searchCalls := 0
			client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/scix/search/") {
					searchCalls++
					if !strings.Contains(r.URL.Path, "/glm/") {
						t.Errorf("gateway error incorrectly fell back: %s", r.URL)
					}
					w.Header().Set("x-service-call-id", "denied-service")
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "not JSON")
			})
			result, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "q"}, searchExecution(client), "")
			var searchErr *SciXSearchError
			if !errors.As(err, &searchErr) || searchErr.StatusCode != status || !searchErr.Terminal || searchCalls != 1 || !reflect.DeepEqual(result.ServiceCallIDs, []string{"denied-service"}) {
				t.Fatalf("calls=%d result=%+v error=%v", searchCalls, result, err)
			}
		})
	}
}

func TestSciXSearchGatewayVersusProviderAuthAndRetry(t *testing.T) {
	attempts := 0
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/glm/") {
			attempts++
			w.Header().Set("x-search-upstream", "1")
			w.Header().Set("x-service-call-id", fmt.Sprintf("glm-%d", attempts))
			// GLM 1113 is explicitly not retried by the desktop adapter.
			w.WriteHeader(503)
			_, _ = io.WriteString(w, `{"error":{"code":1113}}`)
			return
		}
		w.Header().Set("x-service-call-id", "serper-ok")
		_, _ = io.WriteString(w, `{"organic":[]}`)
	})
	result, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "q"}, searchExecution(client), "")
	if err != nil || attempts != 1 || result.Service != "serper" || !reflect.DeepEqual(result.ServiceCallIDs, []string{"glm-1", "serper-ok"}) || result.Sources == nil {
		t.Fatalf("result=%+v err=%v attempts=%d", result, err, attempts)
	}
}

func TestSciXSearchAccountTokenRefresh(t *testing.T) {
	searchCalls := 0
	newToken := makeTestJWT(42, 0, time.Now().Add(24*time.Hour))
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/platform-gateway/v1/account/refresh_token" {
			_, _ = io.WriteString(w, `{"code":0,"data":{"token":"`+newToken+`"}}`)
			return
		}
		if !strings.Contains(r.URL.Path, "/scix/search/glm/") {
			t.Errorf("unexpected refresh request %s", r.URL)
		}
		searchCalls++
		if searchCalls == 1 {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":{"code":"unauthorized"}}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+newToken {
			t.Error("refreshed account token not used")
		}
		_, _ = io.WriteString(w, `{"search_result":[]}`)
	})
	st := client.store.(*protocolAccountStore)
	st.auth.Nickname = "test"
	result, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "q"}, searchExecution(client), "")
	if err != nil || searchCalls != 2 || result.Service != "glm" || st.auth.Token != newToken {
		t.Fatalf("result=%+v error=%v calls=%d", result, err, searchCalls)
	}
}

func TestSciXSearchRejectsRedirectAndRetriesRateLimit(t *testing.T) {
	t.Run("no redirect", func(t *testing.T) {
		redirected := 0
		client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/unexpected" {
				redirected++
				t.Error("native search followed an unapproved redirect")
				return
			}
			w.Header().Set("Location", "/unexpected")
			w.WriteHeader(http.StatusTemporaryRedirect)
		})
		_, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "q", Location: "global"}, searchExecution(client), "")
		if err == nil || redirected != 0 {
			t.Fatalf("redirected=%d error=%v", redirected, err)
		}
	})
	t.Run("429 retry", func(t *testing.T) {
		attempts := 0
		client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.Header().Set("x-service-call-id", fmt.Sprintf("attempt-%d", attempts))
			w.Header().Set("Retry-After", "0")
			w.Header().Set("x-search-upstream", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"limited"}}`)
		})
		result, err := client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "q", Location: "global"}, searchExecution(client), "")
		var searchErr *SciXSearchError
		if !errors.As(err, &searchErr) || searchErr.StatusCode != 429 || searchErr.RetryAfter != "0" || !searchErr.Retryable || attempts != 3 || len(result.ServiceCallIDs) != 3 || len(searchErr.ServiceCallIDs) != 3 {
			t.Fatalf("attempts=%d result=%+v error=%+v", attempts, result, err)
		}
	})
}

func TestSciXSearchCancellationAndMissingAuth(t *testing.T) {
	release := make(chan struct{})
	client := protocolClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := client.DoSciXSearch(ctx, SciXSearchRequest{Query: "q"}, searchExecution(client), "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancellation error=%v", err)
	}
	client.store.(*protocolAccountStore).auth = store.AuthState{}
	_, err = client.DoSciXSearch(context.Background(), SciXSearchRequest{Query: "q"}, searchExecution(client), "")
	if !errors.Is(err, ErrBohriumNotLoggedIn) {
		t.Errorf("missing auth error=%v", err)
	}
}
