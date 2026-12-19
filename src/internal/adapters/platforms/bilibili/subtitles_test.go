package bilibili

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"tangentry/internal/platformfetch"
	"tangentry/internal/subtitles"
)

type subtitlePageFetcher func(context.Context, string, string, platformfetch.Request) (platformfetch.Response, error)

func (f subtitlePageFetcher) Fetch(ctx context.Context, platform, path string, request platformfetch.Request) (platformfetch.Response, error) {
	return f(ctx, platform, path, request)
}

func TestReadSubtitlesUsesLoggedInPageWhenNativeAPIIsRestricted(t *testing.T) {
	var pagePaths []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view", "/x/player/v2", "/x/web-interface/nav":
			w.WriteHeader(http.StatusPreconditionFailed)
		case "/caption.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"页面上下文 AI 字幕"}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	client.PageFetcher = subtitlePageFetcher(func(_ context.Context, platform, path string, request platformfetch.Request) (platformfetch.Response, error) {
		if platform != "bilibili" || request.Method != http.MethodGet || request.Headers["Accept"] != "application/json" {
			t.Fatalf("unexpected page request: %q %q %+v", platform, path, request)
		}
		pagePaths = append(pagePaths, path)
		switch {
		case strings.HasPrefix(path, "/x/web-interface/view?"):
			return platformfetch.Response{Status: http.StatusOK, ContentType: "application/json", URL: "https://api.bilibili.com" + path, Body: `{"code":0,"data":{"aid":11,"title":"页面上下文 AI 字幕","pages":[{"cid":111,"page":1,"part":"页面上下文 AI 字幕"}]}}`}, nil
		case strings.HasPrefix(path, "/x/player/wbi/v2?"):
			parsed, err := url.Parse(path)
			if err != nil {
				t.Fatal(err)
			}
			query := parsed.Query()
			if len(query) != 2 || query.Get("aid") != "11" || query.Get("cid") != "111" {
				t.Fatalf("WBI page request lacks exact aid/cid query: %q", path)
			}
			return platformfetch.Response{Status: http.StatusOK, ContentType: "application/json", URL: "https://api.bilibili.com" + path, Body: `{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"ai-zh","lan_doc":"简体中文 AI","is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/caption.json"}]}}}`}, nil
		case strings.HasPrefix(path, "/x/player/v2?"):
			return platformfetch.Response{Status: http.StatusOK, ContentType: "application/json", URL: "https://api.bilibili.com" + path, Body: `{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"ai-zh","lan_doc":"简体中文 AI","is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/caption.json"}]}}}`}, nil
		default:
			return platformfetch.Response{}, errors.New("unexpected page path")
		}
	})
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "ai" || len(doc.Tracks) != 1 || doc.Tracks[0].Cues[0].Text != "页面上下文 AI 字幕" {
		t.Fatalf("page-context subtitle fallback failed: %+v %v", doc, err)
	}
	if len(pagePaths) != 2 || !strings.HasPrefix(pagePaths[0], "/x/web-interface/view?") || !strings.HasPrefix(pagePaths[1], "/x/player/wbi/v2?") {
		t.Fatalf("unexpected page fallback paths: %v", pagePaths)
	}
	// A healthy logged-in page is a distinct transport, not a page restriction.
	// Native cooldown must not disable it on the next explicit read.
	doc, err = client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "ai" || len(doc.Tracks) != 1 || len(pagePaths) != 4 {
		t.Fatalf("healthy logged-in page disabled by native cooldown: status=%q tracks=%d page=%d err=%v", doc.Status, len(doc.Tracks), len(pagePaths), err)
	}
}

func TestReadSubtitlesKeepsNativeTrackWithoutOpeningPageFallback(t *testing.T) {
	pageCalls := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"页面上下文 AI 字幕","cid":111}}`))
		case "/x/player/v2":
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[{"lan":"zh-CN","lan_doc":"简体中文","subtitle_url":"https://subtitle.hdslb.com/caption.json"}]}}}`))
		case "/caption.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"页面上下文 AI 字幕"}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	client.PageFetcher = subtitlePageFetcher(func(context.Context, string, string, platformfetch.Request) (platformfetch.Response, error) {
		pageCalls++
		return platformfetch.Response{}, errors.New("should not be called")
	})
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "cc" || len(doc.Tracks) != 1 || pageCalls != 0 {
		t.Fatalf("native subtitle did not stay preferred: %+v err=%v pageCalls=%d", doc, err, pageCalls)
	}
}

func TestSelectedSubtitleLanguageRequiresItsPreferredDeclaredBody(t *testing.T) {
	ai := subtitles.Track{Language: "zh-Hans", Automatic: true, Source: "ai", Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "AI fixture"}}}
	part := subtitles.Part{Tracks: []subtitles.Track{ai}, Languages: []subtitles.Language{
		{Language: "zh-Hans", Source: "cc", HasURL: true},
		{Language: "zh-Hans", Source: "ai", Automatic: true, HasURL: true},
		{Language: "zh-CN", Source: "cc", HasURL: true},
	}}
	if subtitlePartHasPreferredBody(part, "zh-Hans") {
		t.Fatal("same-language AI confirmed the preferred CC body")
	}
	part.Languages = part.Languages[1:]
	if !subtitlePartHasPreferredBody(part, "zh-Hans") || subtitlePartHasPreferredBody(part, "en") {
		t.Fatal("selected-language check included unrequested tracks or declarations")
	}
}

func TestReadSubtitlesRecoversPreferredBodyDespiteReadableLowerPriorityTrack(t *testing.T) {
	for _, test := range []struct {
		endpoint string
		selected bool
		language string
	}{{"page", false, "zh-Hans"}, {"signed", false, "zh-Hans"}, {"page", true, "zh-Hans"}, {"signed", true, "zh-Hans"}, {"page", false, "en"}, {"signed", false, "en"}, {"page", false, "zh-Hant"}, {"signed", false, "zh-Hant"}} {
		t.Run(fmt.Sprintf("%s/%s/selected=%t", test.endpoint, test.language, test.selected), func(t *testing.T) {
			endpoint := test.endpoint
			aiLanguage := "ai-zh"
			if test.selected || test.language != "zh-Hans" {
				aiLanguage = test.language
			}
			playerJSON := func(ccURL string) string {
				if test.language != "zh-Hans" {
					return fmt.Sprintf(`{"code":0,"data":{"subtitle":{"list":[{"lan":%q,"is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/ai.json"},{"lan":%q,"subtitle_url":%q}]}}}`, aiLanguage, test.language, ccURL)
				}
				return fmt.Sprintf(`{"code":0,"data":{"subtitle":{"list":[{"lan":%q,"subtitle_url":%q},{"lan":%q,"is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/ai.json"}]}}}`, test.language, ccURL, aiLanguage)
			}
			reads := map[string]int{}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads[r.URL.Path]++
				switch r.URL.Path {
				case "/x/web-interface/view":
					_, _ = w.Write([]byte(`{"code":0,"data":{"aid":11,"title":"Fixture","cid":111}}`))
				case "/x/player/v2":
					_, _ = w.Write([]byte(playerJSON("https://subtitle.hdslb.com/stale.json")))
				case "/x/web-interface/nav":
					_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
				case "/x/player/wbi/v2":
					if r.URL.Query().Get("aid") != "11" || r.URL.Query().Get("bvid") != "" {
						t.Error("WBI recovery did not use known aid/cid identity")
					}
					if r.URL.Query().Get("w_rid") == "" {
						_, _ = w.Write([]byte(playerJSON("https://subtitle.hdslb.com/stale.json")))
						return
					}
					_, _ = w.Write([]byte(playerJSON("https://subtitle.hdslb.com/fresh.json")))
				case "/stale.json":
					w.WriteHeader(http.StatusForbidden)
				case "/ai.json", "/fresh.json":
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"body":[{"from":0,"to":1,"content":%q}]}`, r.URL.Path)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			})
			client := NewClient(subtitleFixtureClient(handler), "")
			client.baseURL = "https://api.fixture.invalid"
			pageCalls := 0
			if endpoint == "page" {
				client.PageFetcher = subtitlePageFetcher(func(_ context.Context, _ string, path string, _ platformfetch.Request) (platformfetch.Response, error) {
					pageCalls++
					if !strings.HasPrefix(path, "/x/player/wbi/v2?") {
						t.Fatalf("unexpected page path: %s", path)
					}
					return platformfetch.Response{Status: http.StatusOK, ContentType: "application/json", Body: playerJSON("https://subtitle.hdslb.com/fresh.json")}, nil
				})
			}
			var doc subtitles.Document
			var err error
			if test.selected {
				doc, err = client.ReadSubtitlesLanguage(context.Background(), "BV17x411w7KC", test.language)
			} else {
				doc, err = client.ReadSubtitles(context.Background(), "BV17x411w7KC")
			}
			if err != nil || doc.Status != "cc" || len(doc.Tracks) != 2 || doc.Tracks[0].Language != test.language || doc.Tracks[0].Cues[0].Text != "/fresh.json" {
				t.Fatalf("lower-priority success suppressed preferred body recovery: %+v %v", doc, err)
			}
			if reads["/stale.json"] != 1 || reads["/ai.json"] != 1 || reads["/fresh.json"] != 1 || endpoint == "page" && (pageCalls != 1 || reads["/x/web-interface/nav"] != 0) {
				t.Fatalf("recovery repeated bodies or continued after success: reads=%v pageCalls=%d", reads, pageCalls)
			}
		})
	}
}

func TestReadSubtitlesRetainsReadableBodyWhenPreferredRecoveryIsRestricted(t *testing.T) {
	for _, test := range []struct {
		stage string
		code  int
	}{{"nav", 429}, {"signed", 429}, {"nav", 412}, {"signed", 412}, {"signed", -352}, {"nav", -401}, {"signed", -401}} {
		t.Run(fmt.Sprintf("%s/%d", test.stage, test.code), func(t *testing.T) {
			reads := map[string]int{}
			restrict := func(w http.ResponseWriter) {
				if test.code < 0 {
					_, _ = fmt.Fprintf(w, `{"code":%d,"message":"restricted fixture"}`, test.code)
				} else {
					w.WriteHeader(test.code)
				}
			}
			client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads[r.URL.Path]++
				switch r.URL.Path {
				case "/x/web-interface/view":
					_, _ = w.Write([]byte(`{"code":0,"data":{"aid":11,"title":"Fixture","cid":111}}`))
				case "/x/player/wbi/v2":
					if r.URL.Query().Get("w_rid") != "" {
						restrict(w)
						return
					}
					_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/stale.json"},{"lan":"ai-zh","is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/ai.json"}]}}}`))
				case "/x/web-interface/nav":
					if test.stage == "nav" {
						restrict(w)
						return
					}
					_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
				case "/stale.json":
					w.WriteHeader(http.StatusForbidden)
				case "/ai.json":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"readable AI fallback"}]}`))
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			})), "")
			client.baseURL = "https://api.fixture.invalid"
			doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
			if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != test.code || len(doc.Tracks) != 1 || doc.Tracks[0].Language != "ai-zh" || len(doc.Parts) != 1 || len(doc.Parts[0].Tracks) != 1 || len(doc.Languages) != 2 {
				t.Fatalf("preferred recovery discarded already-readable captions: %+v %v", doc, err)
			}
			if reads["/stale.json"] != 1 || reads["/ai.json"] != 1 {
				t.Fatal("recovery repeated cached body downloads", reads)
			}
			before := 0
			for _, count := range reads {
				before += count
			}
			doc, err = client.ReadSubtitles(context.Background(), "BV17x411w7KC")
			after := 0
			for _, count := range reads {
				after += count
			}
			if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != test.code || before != after {
				t.Fatal("recovery restriction failed to stop the next request", doc.Status, doc.ErrorCode, before, after, err)
			}
		})
	}
}

func TestReadSubtitlesRetainsFirstPartWhenLaterMetadataTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		laterCalls := 0
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/x/web-interface/view":
				_, _ = w.Write([]byte(`{"code":0,"data":{"title":"Fixture","pages":[{"cid":111,"page":1},{"cid":222,"page":2},{"cid":333,"page":3}]}}`))
			case "/x/player/v2":
				if r.URL.Query().Get("cid") != "111" {
					laterCalls++
					<-r.Context().Done()
					return
				}
				_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/cc.json"}]}}}`))
			case "/cc.json":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"Readable first part"}]}`))
			default:
				t.Errorf("unexpected request: %s", r.URL.Path)
			}
		})
		client := NewClient(subtitleFixtureClient(handler), "")
		client.baseURL = "https://api.fixture.invalid"
		ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
		defer cancel()
		started := time.Now()
		doc, err := client.ReadSubtitles(ctx, "BV17x411w7KC")
		if err != nil || ctx.Err() != nil || time.Since(started) != 3*time.Second || len(doc.Tracks) != 1 || doc.Status != "cc" || len(doc.Parts) != 3 || doc.Parts[1].Status != "error" || doc.Parts[2].Status != "error" || laterCalls != 1 {
			t.Fatalf("optional metadata lost readable first-part body or exhausted deadline: %+v err=%v elapsed=%s calls=%d", doc, err, time.Since(started), laterCalls)
		}
	})
}

func TestReadSubtitlesPreferredRecoveryDistinguishesCancellationFromDeadline(t *testing.T) {
	for _, stage := range []string{"page", "nav", "signed"} {
		for _, selected := range []bool{false, true} {
			for _, canceled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/selected=%t/canceled=%t", stage, selected, canceled), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
						defer cancel()
						reads := map[string]int{}
						finishRecovery := func() {
							if canceled {
								cancel()
							}
							<-ctx.Done()
							reads["recovery-finished"]++
						}
						client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							reads[r.URL.Path]++
							switch r.URL.Path {
							case "/x/web-interface/view":
								_, _ = w.Write([]byte(`{"code":0,"data":{"aid":11,"cid":111,"title":"Fixture"}}`))
							case "/x/player/wbi/v2":
								if r.URL.Query().Get("w_rid") != "" {
									finishRecovery()
									return
								}
								_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/stale.json"},{"lan":"zh-Hans","is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/ai.json"}]}}}`))
							case "/stale.json":
								w.WriteHeader(http.StatusForbidden)
							case "/ai.json":
								w.Header().Set("Content-Type", "application/json")
								_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"readable AI before recovery exits"}]}`))
							case "/x/web-interface/nav":
								if stage == "nav" {
									finishRecovery()
									return
								}
								_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
							default:
								t.Errorf("unexpected request after recovery ended: %s", r.URL.Path)
							}
						})), "")
						if stage == "page" {
							client.PageFetcher = subtitlePageFetcher(func(context.Context, string, string, platformfetch.Request) (platformfetch.Response, error) {
								finishRecovery()
								return platformfetch.Response{}, ctx.Err()
							})
						}
						var doc subtitles.Document
						var err error
						if selected {
							doc, err = client.ReadSubtitlesLanguage(ctx, "BV17x411w7KC", "zh-Hans")
						} else {
							doc, err = client.ReadSubtitles(ctx, "BV17x411w7KC")
						}
						if canceled {
							if !errors.Is(err, context.Canceled) || len(doc.Tracks) != 0 {
								t.Fatalf("explicit cancellation returned partial success: tracks=%d err=%v", len(doc.Tracks), err)
							}
						} else if err != nil || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || len(doc.Languages) != 2 {
							t.Fatalf("recovery deadline discarded readable captions: tracks=%d languages=%d err=%v", len(doc.Tracks), len(doc.Languages), err)
						}
						if reads["recovery-finished"] != 1 || reads["/stale.json"] != 1 || reads["/ai.json"] != 1 {
							t.Fatalf("recovery exit repeated a request: %v", reads)
						}
					})
				})
			}
		}
	}
}

func TestReadSubtitlesStopsBodyAndEndpointFallbackOnCDNRateLimit(t *testing.T) {
	var reads []string
	client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads = append(reads, r.URL.Path)
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"Fixture","pages":[{"cid":111,"page":1},{"cid":222,"page":2}]}}`))
		case "/x/player/v2":
			if r.URL.Query().Get("cid") != "111" {
				t.Error("requested later part after CDN 429")
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/cc.json"},{"lan":"ai-zh","subtitle_url":"https://subtitle.hdslb.com/ai.json"}]}}}`))
		case "/cc.json":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			t.Errorf("requested another body or endpoint after 429: %s", r.URL.Path)
		}
	})), "")
	client.baseURL = "https://api.fixture.invalid"
	client.PageFetcher = subtitlePageFetcher(func(context.Context, string, string, platformfetch.Request) (platformfetch.Response, error) {
		t.Error("opened page fallback after CDN 429")
		return platformfetch.Response{}, errors.New("unexpected fallback")
	})
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != http.StatusTooManyRequests || len(doc.Tracks) != 0 || len(doc.Languages) != 2 || len(reads) != 3 {
		t.Fatalf("CDN rate limit was not preserved: %+v %v reads=%v", doc, err, reads)
	}
}

func TestReadSubtitlesStopsOnAPI429WithoutSwitchingRequestPaths(t *testing.T) {
	for _, stage := range []string{"view", "player", "page-view", "page-player"} {
		t.Run(stage, func(t *testing.T) {
			var paths []string
			pageCalls := 0
			client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case "/x/web-interface/view":
					if stage == "view" {
						w.WriteHeader(http.StatusTooManyRequests)
					} else if stage == "page-view" {
						w.WriteHeader(http.StatusPreconditionFailed)
					} else {
						_, _ = w.Write([]byte(`{"code":0,"data":{"aid":11,"title":"Fixture","cid":111}}`))
					}
				case "/x/player/wbi/v2", "/x/player/v2":
					if stage == "player" {
						w.WriteHeader(http.StatusTooManyRequests)
					} else {
						_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":null}}`))
					}
				default:
					t.Errorf("unexpected fallback after API restriction: %s", r.URL.Path)
				}
			})), "")
			client.baseURL = "https://api.fixture.invalid"
			client.PageFetcher = subtitlePageFetcher(func(context.Context, string, string, platformfetch.Request) (platformfetch.Response, error) {
				pageCalls++
				return platformfetch.Response{Status: http.StatusTooManyRequests}, nil
			})
			doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
			wantRequests, wantPageCalls := 1, 0
			switch stage {
			case "player":
				wantRequests = 2
			case "page-view":
				wantPageCalls = 1
			case "page-player":
				wantRequests, wantPageCalls = 3, 1
			}
			if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != http.StatusTooManyRequests || len(paths) != wantRequests || pageCalls != wantPageCalls {
				t.Fatalf("429 was lost or retried: %+v err=%v paths=%v pageCalls=%d", doc, err, paths, pageCalls)
			}
		})
	}
}

func TestSelectedSubtitleLanguageStopsOnAPI429(t *testing.T) {
	var paths []string
	client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"aid":11,"title":"Fixture","cid":111}}`))
		case "/x/player/wbi/v2":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			t.Errorf("requested another endpoint after 429: %s", r.URL.Path)
		}
	})), "")
	client.baseURL = "https://api.fixture.invalid"
	client.PageFetcher = subtitlePageFetcher(func(context.Context, string, string, platformfetch.Request) (platformfetch.Response, error) {
		t.Error("opened page fallback after selected-language 429")
		return platformfetch.Response{}, errors.New("unexpected fallback")
	})
	doc, err := client.ReadSubtitlesLanguage(context.Background(), "BV17x411w7KC", "zh-Hans")
	if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != http.StatusTooManyRequests || len(doc.Parts) != 1 || doc.Parts[0].Status != "rate_limited" || len(paths) != 2 {
		t.Fatalf("selected-language rate limit was lost: %+v err=%v paths=%v", doc, err, paths)
	}
}

func TestSubtitle429RemainsClassifiedDuringCooldown(t *testing.T) {
	for _, stage := range []string{"view", "cdn"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := 0
				client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests++
					if stage == "view" {
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					switch r.URL.Path {
					case "/x/web-interface/view":
						_, _ = w.Write([]byte(`{"code":0,"data":{"aid":11,"title":"Fixture","cid":111}}`))
					case "/x/player/wbi/v2":
						_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/cc.json"}]}}}`))
					case "/cc.json":
						w.WriteHeader(http.StatusTooManyRequests)
					default:
						t.Errorf("unexpected request after rate limit: %s", r.URL.Path)
					}
				})), "")
				client.baseURL = "https://api.fixture.invalid"
				client.PageFetcher = subtitlePageFetcher(func(context.Context, string, string, platformfetch.Request) (platformfetch.Response, error) {
					t.Error("429 cooldown switched to browser context")
					return platformfetch.Response{}, errors.New("unexpected fallback")
				})
				wantRequests := 1
				if stage == "cdn" {
					wantRequests = 3
				}
				for index, read := range []func() (subtitles.Document, error){
					func() (subtitles.Document, error) { return client.ReadSubtitles(context.Background(), "BV17x411w7KC") },
					func() (subtitles.Document, error) {
						return client.ReadSubtitlesLanguage(context.Background(), "BV17x411w7KC", "zh-Hans")
					},
					func() (subtitles.Document, error) { return client.ReadSubtitles(context.Background(), "BV17x411w7KC") },
				} {
					if index == 2 {
						time.Sleep(59 * time.Second)
					}
					doc, err := read()
					if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != http.StatusTooManyRequests || requests != wantRequests {
						t.Fatalf("cooldown lost 429 or repeated a request: status=%q code=%d err=%v requests=%d want=%d", doc.Status, doc.ErrorCode, err, requests, wantRequests)
					}
				}
				time.Sleep(time.Second)
				doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
				if err != nil || doc.ErrorCode != http.StatusTooManyRequests || requests != wantRequests*2 {
					t.Fatalf("cooldown did not expire: status=%q code=%d err=%v requests=%d", doc.Status, doc.ErrorCode, err, requests)
				}
			})
		})
	}
}

func TestSubtitlePageRestrictionPreservesReadableBodyAndFullCooldown(t *testing.T) {
	for _, stage := range []string{"view", "player", "preferred-recovery"} {
		for _, code := range []int{429, 412, 403, -401, -352, -412, -799, -509} {
			t.Run(fmt.Sprintf("%s/%d", stage, code), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					nativeCalls, pageCalls := 0, 0
					nextRead := false
					client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						nativeCalls++
						switch r.URL.Path {
						case "/x/web-interface/view":
							if stage == "view" {
								w.WriteHeader(http.StatusInternalServerError)
								return
							}
							_, _ = w.Write([]byte(`{"code":0,"data":{"aid":11,"title":"Fixture","cid":111}}`))
						case "/x/player/wbi/v2", "/x/player/v2":
							if stage == "preferred-recovery" {
								_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/stale.json"},{"lan":"ai-zh","is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/ai.json"}]}}}`))
							} else {
								_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
							}
						case "/stale.json":
							w.WriteHeader(http.StatusForbidden)
						case "/ai.json":
							w.Header().Set("Content-Type", "application/json")
							_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"readable AI fallback"}]}`))
						default:
							t.Errorf("native request continued after page restriction: %s", r.URL.Path)
							w.WriteHeader(http.StatusInternalServerError)
						}
					})), "")
					client.baseURL = "https://api.fixture.invalid"
					client.PageFetcher = subtitlePageFetcher(func(_ context.Context, _ string, path string, _ platformfetch.Request) (platformfetch.Response, error) {
						pageCalls++
						if pageCalls > 1 && !nextRead {
							// A later empty endpoint must not erase the first restriction.
							return platformfetch.Response{Status: http.StatusOK, ContentType: "application/json", Body: `{"code":0,"data":{"subtitle":{"subtitles":[]}}}`}, nil
						}
						if stage == "view" && !strings.HasPrefix(path, "/x/web-interface/view?") || stage != "view" && !strings.HasPrefix(path, "/x/player/wbi/v2?") {
							t.Fatal("unexpected page request stage")
						}
						response := platformfetch.Response{Status: http.StatusOK, ContentType: "application/json"}
						if code > 0 {
							response.Status, response.ContentType = code, "text/html"
							response.Body = "private upstream page"
						} else {
							response.Body = fmt.Sprintf(`{"code":%d,"message":"private upstream page"}`, code)
						}
						return response, nil
					})
					doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
					if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != code || pageCalls != 1 || strings.Contains(doc.ErrorMessage, "private upstream") {
						t.Fatalf("page restriction lost or retried: status=%q code=%d native=%d page=%d err=%v", doc.Status, doc.ErrorCode, nativeCalls, pageCalls, err)
					}
					if stage == "preferred-recovery" && (len(doc.Tracks) != 1 || doc.Tracks[0].Language != "ai-zh" || len(doc.Parts) != 1 || doc.Parts[0].Status != "rate_limited") {
						t.Fatal("page restriction discarded already-readable captions")
					}
					initialNative := nativeCalls
					canceled, cancel := context.WithCancel(context.Background())
					cancel()
					if _, err := client.ReadSubtitles(canceled, "BV17x411w7KC"); !errors.Is(err, context.Canceled) || nativeCalls != initialNative || pageCalls != 1 {
						t.Fatal("page cooldown swallowed caller cancellation or made another request")
					}
					time.Sleep(59 * time.Second)
					for _, language := range []string{"", "zh-Hans"} {
						if language == "" {
							doc, err = client.ReadSubtitles(context.Background(), "BV17x411w7KC")
						} else {
							doc, err = client.ReadSubtitlesLanguage(context.Background(), "BV17x411w7KC", language)
						}
						if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != code || nativeCalls != initialNative || pageCalls != 1 {
							t.Fatalf("page restriction cooldown bypassed: status=%q code=%d native=%d page=%d err=%v", doc.Status, doc.ErrorCode, nativeCalls, pageCalls, err)
						}
					}
					time.Sleep(time.Second)
					nextRead = true
					doc, err = client.ReadSubtitles(context.Background(), "BV17x411w7KC")
					if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != code || nativeCalls != initialNative*2 || pageCalls != 2 {
						t.Fatalf("page restriction cooldown did not expire for a full read: status=%q code=%d native=%d page=%d err=%v", doc.Status, doc.ErrorCode, nativeCalls, pageCalls, err)
					}
				})
			})
		}
	}
}

func TestReadSubtitlesUsesWBIBeforeLegacyAIWhenAIDIsKnown(t *testing.T) {
	var paths []string
	client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"aid":11,"title":"Fixture","cid":111}}`))
		case "/x/player/wbi/v2":
			if r.URL.Query().Get("aid") != "11" || r.URL.Query().Get("cid") != "111" || len(r.URL.Query()) != 2 {
				t.Error("primary WBI request did not match aid/cid")
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/cc.json"}]}}}`))
		case "/cc.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"WBI manual track"}]}`))
		default:
			t.Errorf("healthy WBI unnecessarily opened legacy/page/signing path: %s", r.URL.Path)
		}
	})), "")
	client.baseURL = "https://api.fixture.invalid"
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "cc" || len(doc.Tracks) != 1 || len(paths) != 3 {
		t.Fatal("WBI-first read failed", doc, err, paths)
	}
}

func TestReadSubtitlesPreservesExplicitEmptyPageTrackList(t *testing.T) {
	pageCalls := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"aid":11,"title":"无字幕视频","cid":111}}`))
		case "/x/player/v2", "/x/player/wbi/v2":
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":null}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":-412,"message":"restricted"}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	client.PageFetcher = subtitlePageFetcher(func(_ context.Context, _ string, path string, _ platformfetch.Request) (platformfetch.Response, error) {
		pageCalls++
		if !strings.HasPrefix(path, "/x/player/wbi/v2?") {
			t.Fatalf("unexpected page request: %q", path)
		}
		return platformfetch.Response{Status: http.StatusOK, ContentType: "application/json", URL: "https://api.bilibili.com" + path, Body: `{"code":0,"data":{"subtitle":{"subtitles":[]}}}`}, nil
	})
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "none" || doc.ErrorMessage != "" || pageCalls != 1 {
		t.Fatalf("explicitly empty page track list was lost: %+v err=%v pageCalls=%d", doc, err, pageCalls)
	}
}

func TestReadSubtitlesFallsBackToSignedWBIAndKeepsPerPartFailures(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/caption.json" && r.Header.Get("Cookie") != "synthetic=redacted" {
			t.Error("B站 API request did not use configured fixture credentials")
		}
		if r.URL.Path == "/caption.json" && r.Header.Get("Cookie") != "" {
			t.Error("subtitle CDN request unexpectedly received credentials")
		}
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"bvid":"BV17x411w7KC","title":"课程标题","pages":[{"cid":111,"page":1,"part":"第一课"},{"cid":222,"page":2,"part":"第二课"}]}}`))
		case "/x/player/v2":
			_, _ = w.Write([]byte(`{"code":-101,"message":"请先登录"}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/player/wbi/v2":
			if r.URL.Query().Get("cid") == "222" {
				_, _ = w.Write([]byte(`{"code":-101,"message":"请先登录"}`))
				return
			}
			query := r.URL.Query()
			timestamp, parseErr := strconv.ParseInt(query.Get("wts"), 10, 64)
			expected := url.Values{"bvid": {"BV17x411w7KC"}, "cid": {"111"}}
			if parseErr == nil {
				sign(expected, mustFixtureMixinKey(t), timestamp)
			}
			if query.Get("cid") != "111" || parseErr != nil || query.Get("w_rid") != expected.Get("w_rid") {
				t.Errorf("missing or invalid WBI signature: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[{"lan":"zh-CN","lan_doc":"中文 CC","subtitle_url":"https://subtitle.hdslb.com/caption.json","type":0},{"lan":"zh-Hans","lan_doc":"中文 AI","subtitle_url":"https://aisubtitle.hdslb.com/caption.json","ai_type":1},{"lan":"en-US","lan_doc":"English","subtitle_url":"https://subtitle.hdslb.com/caption.json","type":0}]}}}`))
		case "/caption.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"课程标题，欢迎学习这门课程。"}]}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "synthetic=redacted")
	client.baseURL = "https://api.fixture.invalid"

	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Parts) != 2 || doc.Status != "cc" || doc.Parts[0].Status != "cc" || len(doc.Tracks) != 3 || doc.Tracks[0].Language != "zh-CN" || doc.Tracks[1].Language != "zh-Hans" || doc.Parts[1].Status != "error" || doc.Parts[1].ErrorCode != -101 || doc.Parts[1].ErrorMessage != "请先登录" {
		t.Fatalf("unexpected subtitle result: %+v", doc)
	}
	if strings.Contains(doc.Parts[1].ErrorMessage, "cookie") || doc.Tracks[0].Source != "cc" || doc.Tracks[1].Source != "ai" {
		t.Fatalf("missing safe source or error metadata: %+v", doc)
	}
}

func TestReadSubtitlesKeepsExplicitNoCaptionsWhenOtherPlayerFieldIsMissing(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"夹具","cid":111}}`))
		case "/x/player/v2":
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[]}}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/player/wbi/v2":
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":null}}`))
		default:
			t.Errorf("unexpected fixture request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "none" || doc.ErrorMessage != "" {
		t.Fatalf("explicitly empty track list was confused with a missing response field: %+v, %v", doc, err)
	}
}

func TestReadSubtitlesDistinguishesMissingURLFromNoCaptionsAndRetainsAIMismatch(t *testing.T) {
	for _, scenario := range []string{"url_empty", "none", "ai_mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			wbiCalls := 0
			v2Calls := 0
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/x/web-interface/view":
					_, _ = w.Write([]byte(`{"code":0,"data":{"bvid":"BV17x411w7KC","title":"量子计算机的奇妙运行方式","cid":111,"pages":[]}}`))
				case "/x/player/v2":
					v2Calls++
					var body string
					switch scenario {
					case "url_empty":
						body = `{"code":0,"data":{"subtitle":{"list":[{"lan":"zh-CN","lan_doc":"中文","subtitle_url":""}]}}}`
					case "none":
						body = `{"code":0,"data":{"subtitle":{"list":[]}}}`
					case "ai_mismatch":
						body = `{"code":0,"data":{"subtitle":{"list":[{"lan":"zh-Hans","lan_doc":"中文 AI","subtitle_url":"https://aisubtitle.hdslb.com/caption.json","ai_type":1}]}}}`
					}
					_, _ = w.Write([]byte(body))
				case "/x/web-interface/nav":
					_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
				case "/x/player/wbi/v2":
					wbiCalls++
					if r.URL.Query().Get("w_rid") == "" || r.URL.Query().Get("wts") == "" {
						t.Errorf("missing WBI signature: %s", r.URL.RawQuery)
					}
					_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[]}}}`))
				case "/caption.json":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"完全不同的一段内容，重复多次也对不上。"},{"from":1,"to":2,"content":"另一句没有关联的内容。"},{"from":2,"to":3,"content":"第三句无关文本。"}]}`))
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			client := NewClient(subtitleFixtureClient(handler), "")
			client.baseURL = "https://api.fixture.invalid"
			doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"url_empty": "api_empty", "none": "none", "ai_mismatch": "ai_mismatch"}[scenario]
			if doc.Parts[0].Status != want {
				t.Fatalf("got %s, want %s", doc.Parts[0].Status, want)
			}
			if scenario == "url_empty" && (len(doc.Parts[0].Languages) != 1 || doc.Parts[0].Languages[0].HasURL) {
				t.Fatal("empty URL candidate was lost during WBI fallback")
			}
			wantWBICalls, wantV2Calls := 1, 1
			if scenario == "ai_mismatch" {
				wantWBICalls, wantV2Calls = 0, 1
			}
			if wbiCalls != wantWBICalls || v2Calls != wantV2Calls {
				t.Fatalf("player API calls v2=%d WBI=%d, want v2=%d WBI=%d", v2Calls, wbiCalls, wantV2Calls, wantWBICalls)
			}
			if scenario == "ai_mismatch" && len(doc.Parts[0].Tracks) != 1 {
				t.Fatal("mismatched AI track was dropped")
			}
		})
	}
}

func TestReadSubtitlesRateLimitMarksRemainingPartsWithoutBypassingCooldown(t *testing.T) {
	var paths []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?cid="+r.URL.Query().Get("cid"))
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"课程","pages":[{"cid":111,"page":1,"part":"第一课"},{"cid":222,"page":2,"part":"第二课"},{"cid":333,"page":3,"part":"第三课"}]}}`))
		case "/x/player/v2":
			if r.URL.Query().Get("cid") == "111" {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			t.Errorf("cooldown was bypassed with player request: %s", r.URL.RawQuery)
		case "/x/web-interface/nav", "/x/player/wbi/v2":
			t.Errorf("cooldown was bypassed with WBI request: %s", r.URL.Path)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Parts) != 3 || doc.Parts[0].Status != "rate_limited" || doc.Parts[1].Status != "rate_limited" || doc.Parts[2].Status != "rate_limited" {
		t.Fatalf("rate-limited part states not preserved: %+v", doc.Parts)
	}
	if len(paths) != 2 || paths[1] != "/x/player/v2?cid=111" {
		t.Fatalf("subsequent P requests bypassed cooling period: %v", paths)
	}
}

func TestReadSubtitlesOnlyDownloadsFirstPartBodyAndMarksMixedAIMismatch(t *testing.T) {
	bodyRequests := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"量子计算课程","pages":[{"cid":111,"page":1,"part":"第一课"},{"cid":222,"page":2,"part":"第二课"}]}}`))
		case "/x/player/v2":
			if r.URL.Query().Get("cid") == "111" {
				_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[{"lan":"zh-CN","lan_doc":"中文 CC","subtitle_url":"https://subtitle.hdslb.com/cc.json"},{"lan":"zh-Hans","lan_doc":"中文 AI","subtitle_url":"https://aisubtitle.hdslb.com/ai.json","ai_type":1}]}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[{"lan":"zh-CN","lan_doc":"中文 CC","subtitle_url":"https://subtitle.hdslb.com/cc.json"},{"lan":"zh-Hans","lan_doc":"中文 AI","subtitle_url":"https://aisubtitle.hdslb.com/ai.json","ai_type":1}]}}}`))
		case "/cc.json":
			bodyRequests++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"量子计算课程欢迎学习"}]}`))
		case "/ai.json":
			bodyRequests++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"完全无关的话题文本内容"},{"from":1,"to":2,"content":"另外一些不相关句子信息"},{"from":2,"to":3,"content":"更多无关文本继续展开"}]}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil {
		t.Fatal(err)
	}
	if bodyRequests != 2 || len(doc.Parts) != 2 || doc.Status != "cc" || doc.Parts[0].Status != "cc" || !doc.Parts[0].AIMismatch || !doc.Parts[0].Tracks[1].Mismatch {
		t.Fatalf("mixed status or body request policy was wrong: requests=%d document=%+v", bodyRequests, doc)
	}
	if len(doc.Parts[1].Tracks) != 0 || len(doc.Parts[1].Languages) != 2 || doc.Parts[1].Status != "cc" || doc.Parts[1].AIMismatch {
		t.Fatalf("non-current part bodies were fetched or status lost: %+v", doc.Parts[1])
	}
}

func TestSubtitleURLValidationAndSafeErrorText(t *testing.T) {
	for _, raw := range []string{"https://evil.invalid/a", "https://subtitle.hdslb.com:8443/a", "https://user:fixture@subtitle.hdslb.com/a"} {
		if _, err := validateSubtitleURL(raw); err == nil {
			t.Errorf("accepted unsafe subtitle URL %q", raw)
		}
	}
	for raw, want := range map[string]string{
		"//aisubtitle.hdslb.com/caption.json?fixture=1": "https://aisubtitle.hdslb.com/caption.json?fixture=1",
		"http://subtitle.hdslb.com/caption.json":        "https://subtitle.hdslb.com/caption.json",
	} {
		if got, err := validateSubtitleURL(raw); err != nil || got != want {
			t.Errorf("validateSubtitleURL(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	if safe := safeSubtitleText("Cookie=secret bili_jct=synthetic-value https://subtitle.hdslb.com/private?token=x 请登录", 100); strings.Contains(safe, "secret") || strings.Contains(safe, "synthetic-value") || strings.Contains(safe, "https://") || !strings.Contains(safe, "已隐藏") {
		t.Fatalf("unsafe message was not redacted: %q", safe)
	}
}

func TestReadSubtitlesAcceptsProtocolRelativeAIChineseTrack(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"课程","cid":111,"pages":[]}}`))
		case "/x/player/v2":
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[{"lan":"ai-zh","lan_doc":"简体中文 AI","subtitle_url":"//aisubtitle.hdslb.com/caption.json?fixture=1"},{"lan":"en-US","lan_doc":"English","subtitle_url":"https://subtitle.hdslb.com/en.json"}]}}}`))
		case "/caption.json", "/en.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"夹具字幕正文"}]}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "ai" || len(doc.Tracks) != 2 {
		t.Fatalf("protocol-relative subtitle track was not read: %+v, %v", doc, err)
	}
	if doc.Tracks[0].Language != "ai-zh" || doc.Tracks[0].Source != "ai" || !doc.Tracks[0].Automatic || doc.Tracks[0].Label != "简体中文 AI" || doc.Tracks[0].Cues[0].Text != "夹具字幕正文" {
		t.Fatalf("AI Chinese identity or content lost: %+v", doc.Tracks[0])
	}
	if subtitlePriority("ai-zh", "ai") >= subtitlePriority("en-US", "cc") {
		t.Fatal("ai-zh was not prioritized as Chinese")
	}
}

func TestReadSubtitlesFallsBackAcrossPlayerResponseShapesAndReadsAISubtitle(t *testing.T) {
	for _, scenario := range []string{"v2_missing_wbi_subtitles", "v2_subtitles_ai_body", "v2_list_ai_body"} {
		t.Run(scenario, func(t *testing.T) {
			var v2Calls, wbiCalls, aiBodyCalls int
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/x/web-interface/view":
					_, _ = w.Write([]byte(`{"code":0,"data":{"title":"AI字幕读取夹具","cid":111}}`))
				case "/x/player/v2":
					v2Calls++
					switch scenario {
					case "v2_missing_wbi_subtitles":
						_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":null}}`))
					case "v2_subtitles_ai_body":
						_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","lan_doc":"简体中文 AI","subtitle_url":"https://aisubtitle.hdslb.com/ai-caption.json","ai_type":1,"ai_status":2}]}}}`))
					case "v2_list_ai_body":
						_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"list":[{"lan":"zh-Hans","lan_doc":"简体中文 AI","subtitle_url":"https://aisubtitle.hdslb.com/ai-caption.json","ai_type":1}]}}}`))
					}
				case "/x/web-interface/nav":
					_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
				case "/x/player/wbi/v2":
					wbiCalls++
					if scenario == "v2_missing_wbi_subtitles" {
						_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","lan_doc":"简体中文 AI","subtitle_url":"https://aisubtitle.hdslb.com/ai-caption.json","ai_type":1,"ai_status":2}]}}}`))
						return
					}
					// A successful but incomplete WBI response must not erase v2 candidates.
					_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":null}}`))
				case "/ai-caption.json":
					aiBodyCalls++
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"这是来自脱敏 AI 字幕夹具的正文。"}]}`))
				default:
					t.Errorf("unexpected fixture request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			client := NewClient(subtitleFixtureClient(handler), "")
			client.baseURL = "https://api.fixture.invalid"
			doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
			if err != nil {
				t.Fatal(err)
			}
			if doc.Status != "ai" || len(doc.Tracks) != 1 || doc.Tracks[0].Source != "ai" || !doc.Tracks[0].Automatic || doc.Tracks[0].Language != "zh-Hans" || len(doc.Tracks[0].Cues) != 1 || doc.Tracks[0].Cues[0].Text != "这是来自脱敏 AI 字幕夹具的正文。" {
				t.Fatalf("AI subtitle candidate or body was lost: %+v", doc)
			}
			if v2Calls != 1 || aiBodyCalls != 1 {
				t.Fatalf("unexpected calls: v2=%d AI bodies=%d", v2Calls, aiBodyCalls)
			}
			wantWBICalls := 0
			if scenario == "v2_missing_wbi_subtitles" {
				wantWBICalls = 1
			}
			if wbiCalls != wantWBICalls {
				t.Fatalf("WBI calls=%d, want %d", wbiCalls, wantWBICalls)
			}
		})
	}
}

func TestReadSubtitlesKeepsInvalidAIContentErrorWhenWBIHasNoSubtitleField(t *testing.T) {
	var wbiCalls int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"夹具","cid":111}}`))
		case "/x/player/v2":
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","lan_doc":"简体中文 AI","subtitle_url":"https://aisubtitle.hdslb.com/invalid.json","ai_type":1}]}}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/player/wbi/v2":
			wbiCalls++
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":null}}`))
		case "/invalid.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"body":[]}`))
		default:
			t.Errorf("unexpected fixture request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "error" || doc.ErrorMessage != "字幕 CDN 内容无效（HTTP 200，application/json）。" || len(doc.Parts[0].Languages) != 1 || !doc.Parts[0].Languages[0].HasURL || wbiCalls != 1 {
		t.Fatalf("invalid AI body was not reported distinctly from missing API fields: %+v, %v (WBI %d)", doc, err, wbiCalls)
	}
}

func TestReadSubtitlesPreservesLoginErrorWhenWBIHasNoTracks(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"夹具","cid":111}}`))
		case "/x/player/v2":
			_, _ = w.Write([]byte(`{"code":-101,"message":"请先登录"}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/player/wbi/v2":
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[]}}}`))
		default:
			t.Errorf("unexpected fixture request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "error" || doc.ErrorCode != -101 || doc.ErrorMessage != "请先登录" {
		t.Fatalf("login-required result was replaced by the empty WBI response: %+v, %v", doc, err)
	}
}

func TestReadSubtitlesMapsNeedLoginSubtitleToLoginRequired(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"需要登录的字幕","cid":111}}`))
		case "/x/player/v2":
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[]},"need_login_subtitle":true}}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "login_required" || len(doc.Parts) != 1 || doc.Parts[0].Status != "login_required" {
		t.Fatalf("need_login_subtitle was not preserved: %+v, %v", doc, err)
	}
	if !strings.Contains(doc.ErrorMessage, "登录") || !strings.Contains(doc.Parts[0].ErrorMessage, "登录") {
		t.Fatalf("login guidance missing: %+v", doc)
	}
}

func TestPlayerSubtitleResponseRecognizesBothTrackCollectionFields(t *testing.T) {
	for name, raw := range map[string]string{
		"missing":          `{"subtitle":null}`,
		"empty subtitles":  `{"subtitle":{"subtitles":[]}}`,
		"empty list":       `{"subtitle":{"list":[]}}`,
		"both collections": `{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://aisubtitle.hdslb.com/ai.json","ai_type":1}],"list":[{"lan":"en","subtitle_url":"https://subtitle.hdslb.com/en.json"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var response playerSubtitleResponse
			if err := json.Unmarshal([]byte(raw), &response); err != nil {
				t.Fatal(err)
			}
			if name == "missing" {
				if response.hasTrackList() || len(response.candidates()) != 0 {
					t.Fatal("missing subtitle field was treated as an empty track list")
				}
				return
			}
			if !response.hasTrackList() {
				t.Fatal("explicit track-list response shape was not recognized")
			}
			if name == "both collections" && len(response.candidates()) != 2 {
				t.Fatalf("one track collection was lost: %+v", response.candidates())
			}
		})
	}
}

func TestReadSubtitlesMaps412HTMLAndBiliRestrictionCodes(t *testing.T) {
	t.Run("412 html view", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = w.Write([]byte("<html>fixture block page</html>"))
		})
		client := NewClient(subtitleFixtureClient(handler), "")
		client.baseURL = "https://api.fixture.invalid"
		doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
		if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != http.StatusPreconditionFailed || !strings.Contains(doc.ErrorMessage, "HTTP 412 text/html") || strings.Contains(doc.ErrorMessage, "fixture block page") {
			t.Fatalf("412 HTML response was not safely classified: %+v, %v", doc, err)
		}
	})
	t.Run("api -352", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/x/web-interface/view":
				_, _ = w.Write([]byte(`{"code":0,"data":{"title":"夹具","cid":111}}`))
			case "/x/player/v2":
				_, _ = w.Write([]byte(`{"code":-352,"message":"risk fixture"}`))
			default:
				t.Errorf("unexpected request: %s", r.URL.Path)
			}
		})
		client := NewClient(subtitleFixtureClient(handler), "")
		client.baseURL = "https://api.fixture.invalid"
		doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
		if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != -352 || strings.Contains(doc.ErrorMessage, "risk fixture") {
			t.Fatalf("-352 response was not safely classified: %+v, %v", doc, err)
		}
	})
}

func TestSubtitleCDNUsesConfiguredUserAgentWithoutCredentials(t *testing.T) {
	for _, configured := range []string{"", "Fixture Browser/2026"} {
		t.Run(fmt.Sprintf("configured=%t", configured != ""), func(t *testing.T) {
			requests, cookieReads := 0, 0
			httpClient := subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				want := configured
				if want == "" {
					want = userAgent
				}
				if r.Header.Get("User-Agent") != want {
					t.Error("caption body did not use the configured browser User-Agent")
				}
				if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
					t.Error("caption CDN received credentials")
				}
				if r.Header.Get("Referer") != "https://www.bilibili.com/" {
					t.Error("caption CDN lost its platform referer")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"fixture caption"}]}`))
			}))
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			cdn, _ := url.Parse("https://subtitle.hdslb.com/caption.json")
			jar.SetCookies(cdn, []*http.Cookie{{Name: "synthetic", Value: "private-fixture"}})
			httpClient.Jar = jar
			client := NewClient(httpClient, "synthetic=private-fixture")
			client.SetCookieProvider(func(string) string {
				cookieReads++
				return "synthetic=private-fixture"
			})
			client.SetUserAgentProvider(func(string) string { return configured })
			cues, err := client.fetchSubtitleCues(context.Background(), cdn.String())
			if err != nil || len(cues) != 1 || requests != 1 || cookieReads != 0 || httpClient.Jar != jar {
				t.Fatalf("caption browser identity or credential isolation failed: cues=%d requests=%d cookieReads=%d err=%v", len(cues), requests, cookieReads, err)
			}
		})
	}
}

func TestSubtitleCDNRedirectIsNotFollowed(t *testing.T) {
	requests := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Redirect(w, r, "https://evil.invalid/redirected-caption.json", http.StatusFound)
	})
	client := NewClient(subtitleFixtureClient(handler), "synthetic=redacted")
	cues, err := client.fetchSubtitleCues(context.Background(), "https://subtitle.hdslb.com/redirect.json")
	if err == nil || len(cues) != 0 || requests != 1 {
		t.Fatalf("CDN redirect was not rejected: cues=%d requests=%d err=%v", len(cues), requests, err)
	}
}

func TestReadSubtitlesCapsPrefetchAndLoadsSelectedTrackOnDemand(t *testing.T) {
	bodyReads := map[string]int{}
	var payload strings.Builder
	payload.WriteString(`{"code":0,"data":{"subtitle":{"list":[`)
	for i := 0; i < maxSubtitleTracks; i++ {
		if i > 0 {
			payload.WriteByte(',')
		}
		language, label := fmt.Sprintf("lang-%02d", i), fmt.Sprintf("Language %02d", i)
		switch i {
		case 0:
			language, label = "zh-Hans", "简体中文 CC"
		case 1:
			language, label = "ai-zh", "简体中文 AI"
		case 20:
			language, label = "ai-en", "英语 AI"
		case 21:
			language, label = "ai-ja", "日语 AI"
		}
		fmt.Fprintf(&payload, `{"lan":%q,"lan_doc":%q,"subtitle_url":"https://subtitle.hdslb.com/%02d.json"}`, language, label, i)
	}
	payload.WriteString(`]}}}`)
	validBody := `{"body":[{"from":0,"to":1,"content":"on demand"}]}`
	validBody += strings.Repeat(" ", (900<<10)-len(validBody))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"title":"Fixture","cid":111,"pages":[]}}`))
		case "/x/player/v2":
			_, _ = w.Write([]byte(payload.String()))
		default:
			bodyReads[r.URL.Path]++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(validBody))
		}
	})
	client := NewClient(subtitleFixtureClient(handler), "")
	client.baseURL = "https://api.fixture.invalid"
	doc, err := client.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || len(doc.Languages) != maxSubtitleTracks || len(doc.Tracks) != 18 || bodyReads["/00.json"] != 1 || bodyReads["/20.json"] != 0 {
		t.Fatalf("prefetch budget or metadata contract failed: tracks=%d langs=%d reads=%v err=%v", len(doc.Tracks), len(doc.Languages), bodyReads, err)
	}
	if doc.Tracks[0].Language != "zh-Hans" || doc.Tracks[1].Language != "ai-zh" {
		t.Fatalf("default language priority did not select Simplified CC then AI: %+v", doc.Tracks[:2])
	}
	if !hasSubtitleLanguage(doc.Languages, "ai-en") || !hasSubtitleLanguage(doc.Languages, "ai-ja") {
		t.Fatal("AI language metadata was omitted after the body budget")
	}
	selected, err := client.ReadSubtitlesLanguage(context.Background(), "BV17x411w7KC", "ai-en")
	if err != nil || len(selected.Tracks) != 1 || selected.Tracks[0].Language != "ai-en" || selected.Tracks[0].Cues[0].Text != "on demand" {
		t.Fatalf("selected track was not loaded: %+v %v", selected, err)
	}
	if bodyReads["/00.json"] != 1 || bodyReads["/20.json"] != 1 || len(bodyReads) != 19 {
		t.Fatalf("on-demand read repeated prefetched tracks or the budget blocked the selected language: %v", bodyReads)
	}
	if _, err := client.ReadSubtitlesLanguage(context.Background(), "BV17x411w7KC", "../private"); err == nil {
		t.Fatal("unsafe language selector accepted")
	}
}

func hasSubtitleLanguage(values []subtitles.Language, language string) bool {
	for _, value := range values {
		if value.Language == language {
			return true
		}
	}
	return false
}

func TestSubtitlePrefetchReadsPreferredBodyBeforeLowerPriorityCandidates(t *testing.T) {
	var paths []string
	client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"fixture"}]}`))
	})), "")
	candidates := []playerSubtitle{
		{Language: "en", URL: "https://subtitle.hdslb.com/en.json"},
		{Language: "ai-zh", URL: "https://subtitle.hdslb.com/ai.json"},
		{Language: "zh-Hans", URL: "https://subtitle.hdslb.com/cc.json"},
	}
	budget := maxSubtitleBodies
	part := client.buildSubtitlePart(context.Background(), candidates, "fixture", true, "", &budget)
	if len(paths) != 3 || paths[0] != "/cc.json" || paths[1] != "/ai.json" || part.Status != "cc" || candidates[0].Language != "en" {
		t.Fatal("preferred tracks must be fetched first without mutating API metadata", paths, part, candidates)
	}
}

func TestSubtitlePrefetchKeepsLanguageOrderAndReadsSameLanguageManualBeforeAI(t *testing.T) {
	var paths []string
	client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"fixture"}]}`))
	})), "")
	candidates := []playerSubtitle{
		{Language: "en", IsAI: true, URL: "https://subtitle.hdslb.com/en-ai.json"},
		{Language: "ja", URL: "https://subtitle.hdslb.com/ja.json"},
		{Language: "en", URL: "https://subtitle.hdslb.com/en-cc.json"},
	}
	part := client.buildSubtitlePart(context.Background(), candidates, "fixture", true, "", nil)
	if strings.Join(paths, ",") != "/en-cc.json,/en-ai.json,/ja.json" || part.Status != "cc" || len(part.Tracks) != 3 || part.Tracks[0].Automatic || part.Tracks[0].Language != "en" || part.Tracks[1].Language != "en" || !part.Tracks[1].Automatic || part.Languages[0].Automatic || !candidates[0].IsAI {
		t.Fatal("same-language ordering lost manual priority, language grouping or input immutability")
	}
}

func TestSubtitlePrefetchPrefersGenericManualChineseWhenAIIsDeclaredFirst(t *testing.T) {
	var paths []string
	client := NewClient(subtitleFixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"fixture"}]}`))
	})), "")
	candidates := []playerSubtitle{
		{Language: "ai-zh", IsAI: true, URL: "https://subtitle.hdslb.com/ai.json"},
		{Language: "zh", URL: "https://subtitle.hdslb.com/cc.json"},
	}
	part := client.buildSubtitlePart(context.Background(), candidates, "fixture", true, "", nil)
	if strings.Join(paths, ",") != "/cc.json,/ai.json" || part.Status != "cc" || len(part.Tracks) != 2 || part.Tracks[0].Language != "zh" || part.Tracks[0].Automatic {
		t.Fatalf("generic manual Chinese did not win mixed declaration: paths=%v part=%+v", paths, part)
	}
}

func TestSubtitlePriorityAndMismatchArePure(t *testing.T) {
	var explicitAI playerSubtitle
	if json.Unmarshal([]byte(`{"lan":"zh-Hans","is_ai_subtitle":true}`), &explicitAI) != nil || subtitleSource(explicitAI) != "ai" {
		t.Fatal("explicit AI flag was misclassified as manual CC", explicitAI)
	}
	if subtitlePriority("zh-CN", "cc") >= subtitlePriority("zh-Hans", "ai") || subtitlePriority("zh-Hans", "ai") >= subtitlePriority("en", "cc") {
		t.Fatal("subtitle priority is not CC zh, AI zh, then other")
	}
	if subtitlePriority("zh-TW", "cc") <= subtitlePriority("zh-Hans", "ai") || subtitlePriority("zh", "cc") >= subtitlePriority("zh-Hans", "ai") || subtitlePriority("ai-zh", "ai") != subtitlePriority("zh-Hans", "ai") || subtitlePriority("ai-zh", "ai") >= subtitlePriority("en", "cc") {
		t.Fatal("explicit Simplified CC and generic Chinese CC must outrank AI, while Traditional Chinese remains lower priority")
	}
	for _, language := range []string{"ai-zh", "zh-CN", "zh-Hans", "zh-Hant"} {
		if !isChineseSubtitleLanguage(language) {
			t.Errorf("%q was not recognized as Chinese", language)
		}
	}
	for _, language := range []string{"ai-zh-Hant", "zh-TW", "zh-HK"} {
		if !isTraditionalChineseSubtitleLanguage(language) {
			t.Errorf("%q was not recognized as traditional Chinese", language)
		}
	}
	track := subtitlesTrackForMismatchFixture()
	if !aiSubtitleMismatch(track, "量子计算机的奇妙运行方式") || aiSubtitleMismatch(track, "课程讲解欢迎大家学习") {
		t.Fatal("AI title relevance heuristic did not discriminate")
	}
	productTitleTrack := subtitles.Track{Automatic: true, Cues: []subtitles.Cue{
		{Text: "今天我们来聊聊本地做 AI 短剧到底需要什么。"},
		{Text: "不需要把品牌和具体型号完整念出来，重点是实际制作流程。"},
	}}
	if aiSubtitleMismatch(productTitleTrack, "做AI短剧，本地0费用真的可以吗？联想 YOGA Pro 15 RTX Spark 笔记本电脑") {
		t.Fatal("topic overlap in a product title was incorrectly marked as mismatched")
	}
}

func mustFixtureMixinKey(t *testing.T) string {
	t.Helper()
	key, err := deriveKey("7cd084941338484aae1ad9425b84077c4932caff0ff746eab6f01bf08b70ac45")
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func subtitlesTrackForMismatchFixture() subtitles.Track {
	return subtitles.Track{Automatic: true, Cues: []subtitles.Cue{{Text: "课程讲解欢迎大家学习相关内容"}, {Text: "这里继续介绍课程讲解的主要内容"}, {Text: "第三段学习内容给出复习建议"}}}
}

func subtitleFixtureClient(handler http.Handler) *http.Client {
	return &http.Client{Transport: subtitleFixtureTransport{handler: handler}}
}

type subtitleFixtureTransport struct {
	handler http.Handler
}

func (t subtitleFixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	copy := request.Clone(request.Context())
	if request.URL.Hostname() == "subtitle.hdslb.com" || request.URL.Hostname() == "aisubtitle.hdslb.com" {
		copy.URL = &url.URL{Path: request.URL.Path, RawQuery: request.URL.RawQuery}
	}
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, copy)
	return recorder.Result(), nil
}
