package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"tangentry/internal/adapters/platforms/bilibili"
	"tangentry/internal/adapters/tools"
	"tangentry/internal/config"
	"tangentry/internal/platformfetch"
	"tangentry/internal/subtitles"
)

type bilibiliSubtitleRoundTrip func(*http.Request) (*http.Response, error)

func (f bilibiliSubtitleRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type bilibiliSubtitlePageFetch func(context.Context, string, string, platformfetch.Request) (platformfetch.Response, error)

func (f bilibiliSubtitlePageFetch) Fetch(ctx context.Context, platform, path string, request platformfetch.Request) (platformfetch.Response, error) {
	return f(ctx, platform, path, request)
}

func TestBilibiliComposedPageRestrictionCannotConfirmAbsence(t *testing.T) {
	for _, code := range []int{429, 412, -352, -401} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			const id = "BV17x411w7KC"
			requests, pageCalls := 0, 0
			client := bilibili.NewClient(&http.Client{Transport: bilibiliSubtitleRoundTrip(func(r *http.Request) (*http.Response, error) {
				requests++
				body := `{"code":0,"data":{}}`
				if r.URL.Path == "/x/web-interface/view" {
					body = `{"code":0,"data":{"aid":11,"cid":111,"title":"Fixture"}}`
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}, "")
			client.PageFetcher = bilibiliSubtitlePageFetch(func(context.Context, string, string, platformfetch.Request) (platformfetch.Response, error) {
				pageCalls++
				response := platformfetch.Response{Status: http.StatusOK, ContentType: "application/json"}
				if pageCalls > 1 {
					response.Body = `{"code":0,"data":{"subtitle":{"subtitles":[]}}}`
				} else if code > 0 {
					response.Status, response.ContentType, response.Body = code, "text/html", "private upstream page"
				} else {
					response.Body = fmt.Sprintf(`{"code":%d,"message":"private upstream page"}`, code)
				}
				return response, nil
			})
			var toolCalls []string
			service := subtitles.NewService(subtitleProvider{bilibili: client, ytdlp: providerFixture{doc: subtitles.Document{VideoID: id, Status: "none"}, readIDs: &toolCalls}})
			defer service.Close()
			doc, err := service.Read(context.Background(), id)
			if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != code || len(doc.Tracks) != 0 || requests != 3 || pageCalls != 1 || strings.Contains(doc.ErrorMessage, "private upstream") {
				t.Fatalf("composed reader hid or repeated page restriction: status=%q code=%d native=%d page=%d err=%v", doc.Status, doc.ErrorCode, requests, pageCalls, err)
			}
			wantToolCalls := 1
			if code == 429 {
				wantToolCalls = 0
			}
			if len(toolCalls) != wantToolCalls {
				t.Fatal("page restriction bypassed tool fallback policy")
			}
		})
	}
}

func TestBilibiliComposedReadRecoversPreferredCCWithoutRefresh(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("POSIX process fixture")
	}
	const id = "BV17x411w7KC"
	calls := map[string]int{}
	client := bilibili.NewClient(&http.Client{Transport: bilibiliSubtitleRoundTrip(func(r *http.Request) (*http.Response, error) {
		key := r.URL.Hostname() + r.URL.Path
		calls[key]++
		status, body := http.StatusOK, ""
		switch key {
		case "api.bilibili.com/x/web-interface/view":
			body = `{"code":0,"data":{"aid":11,"title":"Caption fixture","cid":111}}`
		case "api.bilibili.com/x/player/wbi/v2":
			if r.URL.Query().Get("aid") != "11" || r.URL.Query().Get("cid") != "111" {
				t.Fatal("subtitle request lost exact video part identity")
			}
			body = `{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/stale.json"},{"lan":"ai-zh","is_ai_subtitle":true,"subtitle_url":"https://aisubtitle.hdslb.com/ai.json"},{"lan":"en","subtitle_url":"https://subtitle.hdslb.com/en.json"}]}}}`
		case "api.bilibili.com/x/web-interface/nav":
			body = `{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`
		case "subtitle.hdslb.com/stale.json":
			status = http.StatusForbidden
		case "aisubtitle.hdslb.com/ai.json":
			body = `{"body":[{"from":0,"to":1,"content":"native AI caption"}]}`
		case "subtitle.hdslb.com/en.json":
			body = `{"body":[{"from":0,"to":1,"content":"verified native English CC"}]}`
		default:
			t.Fatalf("unexpected request %s", key)
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}, "")
	root := t.TempDir()
	logPath := filepath.Join(root, "calls")
	exe := filepath.Join(root, "yt-dlp-fixture")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
printf 'read\n' >> '%s'
printf '%%s\n' '{"id":"%s_p1","subtitles":{"zh-Hans":[{"ext":"srt","data":"1\n00:00:00,000 --> 00:00:01,000\nrecovered preferred CC\n"}],"ai-zh":[{"ext":"srt","data":"1\n00:00:00,000 --> 00:00:01,000\ndifferent tool AI caption\n"}],"en":[{"ext":"srt","data":"1\n00:00:00,000 --> 00:00:01,000\ndifferent tool English caption\n"}]}}'
`, logPath, id)
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	toolkit := tools.New(config.Config{YTDLPPath: exe, FFmpegPath: filepath.Join(root, "missing-ffmpeg")})
	service := subtitles.NewService(subtitleProvider{bilibili: client, ytdlp: toolkit})
	defer service.Close()
	doc, err := service.Read(context.Background(), id)
	if err != nil || doc.Status != "cc" || len(doc.Tracks) != 3 || doc.Tracks[0].Language != "zh-Hans" || doc.Tracks[0].Automatic || doc.Tracks[0].Source != "yt-dlp" || doc.Tracks[0].Cues[0].Text != "recovered preferred CC" {
		t.Fatalf("first composed read did not recover preferred captions: %+v %v", doc, err)
	}
	if !doc.Tracks[1].Automatic || doc.Tracks[1].Source != "ai" || doc.Tracks[1].Cues[0].Text != "native AI caption" || doc.Tracks[2].Source != "cc" || doc.Tracks[2].Language != "en" || doc.Tracks[2].Cues[0].Text != "verified native English CC" || len(doc.Parts) != 1 || doc.Parts[0].Status != "cc" || len(doc.Languages) != 3 || len(doc.Parts[0].Tracks) != 3 {
		t.Fatal("recovery lost AI classification or part metadata", doc)
	}
	log, err := os.ReadFile(logPath)
	if err != nil || string(log) != "read\n" || calls["api.bilibili.com/x/web-interface/view"] != 1 || calls["api.bilibili.com/x/player/wbi/v2"] != 2 || calls["subtitle.hdslb.com/stale.json"] != 1 || calls["aisubtitle.hdslb.com/ai.json"] != 1 || calls["subtitle.hdslb.com/en.json"] != 1 {
		t.Fatalf("first read repeated extraction or body downloads: calls=%v tool=%q err=%v", calls, log, err)
	}
}

func TestBilibiliComposedDefaultReadRecoversSameLanguageManualCaptionsWithoutRefresh(t *testing.T) {
	for _, language := range []string{"en", "zh-Hant"} {
		t.Run(language, func(t *testing.T) {
			const id = "BV17x411w7KC"
			requests := map[string]int{}
			client := bilibili.NewClient(&http.Client{Transport: bilibiliSubtitleRoundTrip(func(r *http.Request) (*http.Response, error) {
				key := r.URL.Hostname() + r.URL.Path
				requests[key]++
				status, body := http.StatusOK, ""
				switch key {
				case "api.bilibili.com/x/web-interface/view":
					body = `{"code":0,"data":{"aid":11,"cid":111,"title":"Fixture"}}`
				case "api.bilibili.com/x/player/wbi/v2":
					if r.URL.Query().Get("aid") != "11" || r.URL.Query().Get("cid") != "111" {
						t.Fatal("recovery lost exact video part identity")
					}
					body = fmt.Sprintf(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":%q,"subtitle_url":"https://subtitle.hdslb.com/stale.json"},{"lan":%q,"is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/ai.json"}]}}}`, language, language)
				case "subtitle.hdslb.com/stale.json":
					status = http.StatusForbidden
				case "subtitle.hdslb.com/ai.json":
					body = `{"body":[{"from":0,"to":1,"content":"readable native AI before CC recovery"}]}`
				case "subtitle.hdslb.com/fresh.json":
					body = `{"body":[{"from":0,"to":1,"content":"manual CC recovered in first composed read"}]}`
				default:
					t.Fatal("unexpected request after preferred caption recovery")
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}, "")
			pageCalls := 0
			client.PageFetcher = bilibiliSubtitlePageFetch(func(_ context.Context, platform, path string, _ platformfetch.Request) (platformfetch.Response, error) {
				pageCalls++
				if platform != "bilibili" || path != "/x/player/wbi/v2?aid=11&cid=111" {
					t.Fatal("unexpected page recovery identity")
				}
				return platformfetch.Response{Status: http.StatusOK, ContentType: "application/json", Body: fmt.Sprintf(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":%q,"subtitle_url":"https://subtitle.hdslb.com/fresh.json"}]}}}`, language)}, nil
			})
			var fallbackCalls []string
			service := subtitles.NewService(subtitleProvider{bilibili: client, ytdlp: providerFixture{err: subtitles.ErrUnavailable, readIDs: &fallbackCalls}})
			defer service.Close()
			doc, err := service.Read(context.Background(), id)
			if err != nil || doc.Status != "cc" || len(doc.Tracks) != 2 || doc.Tracks[0].Automatic || doc.Tracks[0].Language != language || doc.Tracks[0].Cues[0].Text != "manual CC recovered in first composed read" || !doc.Tracks[1].Automatic || pageCalls != 1 || len(fallbackCalls) != 0 {
				t.Fatalf("default composed read stopped at same-language AI: status=%s tracks=%d page=%d tool=%d err=%v", doc.Status, len(doc.Tracks), pageCalls, len(fallbackCalls), err)
			}
			if len(doc.Parts) != 1 || doc.Parts[0].Status != "cc" || len(doc.Parts[0].Tracks) != 2 || requests["api.bilibili.com/x/web-interface/view"] != 1 || requests["api.bilibili.com/x/player/wbi/v2"] != 1 || requests["subtitle.hdslb.com/stale.json"] != 1 || requests["subtitle.hdslb.com/ai.json"] != 1 || requests["subtitle.hdslb.com/fresh.json"] != 1 || len(requests) != 5 {
				t.Fatal("recovered captions lost part metadata or repeated requests")
			}
		})
	}
}

func TestBilibiliComposedPreferredRecoveryDeadlineRetainsBodyButCancellationStopsFallback(t *testing.T) {
	for _, selected := range []bool{false, true} {
		for _, canceled := range []bool{false, true} {
			t.Run(fmt.Sprintf("selected=%t/canceled=%t", selected, canceled), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					requests := 0
					client := bilibili.NewClient(&http.Client{Transport: bilibiliSubtitleRoundTrip(func(r *http.Request) (*http.Response, error) {
						requests++
						status, body := http.StatusOK, ""
						switch r.URL.Hostname() + r.URL.Path {
						case "api.bilibili.com/x/web-interface/view":
							body = `{"code":0,"data":{"aid":11,"cid":111,"title":"Fixture"}}`
						case "api.bilibili.com/x/player/wbi/v2":
							body = `{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/stale.json"},{"lan":"zh-Hans","is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/ai.json"}]}}}`
						case "subtitle.hdslb.com/stale.json":
							status = http.StatusForbidden
						case "subtitle.hdslb.com/ai.json":
							body = `{"body":[{"from":0,"to":1,"content":"readable native fallback"}]}`
						case "api.bilibili.com/x/web-interface/nav":
							if canceled {
								cancel()
							}
							<-r.Context().Done()
							return nil, r.Context().Err()
						default:
							t.Fatal("unexpected composed recovery request")
						}
						return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
					})}, "")
					var fallbackCalls []string
					service := subtitles.NewService(subtitleProvider{bilibili: client, ytdlp: providerFixture{err: subtitles.ErrUnavailable, readIDs: &fallbackCalls}})
					defer service.Close()
					started := time.Now()
					var doc subtitles.Document
					var err error
					if selected {
						doc, err = service.ReadLanguage(ctx, "BV17x411w7KC", "zh-Hans")
					} else {
						doc, err = service.Read(ctx, "BV17x411w7KC")
					}
					if canceled {
						if !errors.Is(err, context.Canceled) || len(doc.Tracks) != 0 || len(fallbackCalls) != 0 {
							t.Fatalf("canceled composed read returned captions or invoked fallback: tracks=%d tool=%d err=%v", len(doc.Tracks), len(fallbackCalls), err)
						}
					} else if err != nil || ctx.Err() != nil || time.Since(started) != 18*time.Second || doc.Status != "error" || doc.ErrorMessage == "" || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || len(doc.Parts) != 1 || len(doc.Parts[0].Tracks) != 1 || len(fallbackCalls) != 1 {
						t.Fatalf("deadline lost native body, fallback budget or partial failure: status=%s tracks=%d tool=%d elapsed=%s err=%v", doc.Status, len(doc.Tracks), len(fallbackCalls), time.Since(started), err)
					}
					if requests != 5 {
						t.Fatalf("composed recovery repeated native requests: %d", requests)
					}
				})
			})
		}
	}
}

func TestBilibiliComposed429CooldownNeverInvokesToolFallback(t *testing.T) {
	for _, stage := range []string{"api", "cdn", "preferred-recovery"} {
		t.Run(stage, func(t *testing.T) {
			requests := 0
			client := bilibili.NewClient(&http.Client{Transport: bilibiliSubtitleRoundTrip(func(r *http.Request) (*http.Response, error) {
				requests++
				status, body := http.StatusTooManyRequests, ""
				if stage == "preferred-recovery" {
					switch r.URL.Hostname() + r.URL.Path {
					case "api.bilibili.com/x/web-interface/view":
						status, body = http.StatusOK, `{"code":0,"data":{"aid":11,"title":"Fixture","cid":111}}`
					case "api.bilibili.com/x/player/wbi/v2":
						if r.URL.Query().Get("w_rid") == "" {
							status, body = http.StatusOK, `{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/stale.json"},{"lan":"ai-zh","is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/ai.json"}]}}}`
						}
					case "api.bilibili.com/x/web-interface/nav":
						status, body = http.StatusOK, `{"code":0,"data":{"wbi_img":{"img_url":"https://fixture.invalid/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://fixture.invalid/4932caff0ff746eab6f01bf08b70ac45.png"}}}`
					case "subtitle.hdslb.com/stale.json":
						status = http.StatusForbidden
					case "subtitle.hdslb.com/ai.json":
						status, body = http.StatusOK, `{"body":[{"from":0,"to":1,"content":"readable AI fallback"}]}`
					default:
						t.Fatal("unexpected request during preferred caption recovery")
					}
				} else if stage == "cdn" {
					switch r.URL.Hostname() + r.URL.Path {
					case "api.bilibili.com/x/web-interface/view":
						status, body = http.StatusOK, `{"code":0,"data":{"aid":11,"title":"Fixture","cid":111}}`
					case "api.bilibili.com/x/player/wbi/v2":
						status, body = http.StatusOK, `{"code":0,"data":{"subtitle":{"subtitles":[{"lan":"zh-Hans","subtitle_url":"https://subtitle.hdslb.com/cc.json"}]}}}`
					case "subtitle.hdslb.com/cc.json":
					default:
						t.Fatal("unexpected request after caption CDN rate limit")
					}
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}, "")
			var fallbackCalls []string
			service := subtitles.NewService(subtitleProvider{bilibili: client, ytdlp: providerFixture{doc: providerFallbackDocument(), readIDs: &fallbackCalls}})
			defer service.Close()
			wantRequests := 1
			if stage == "cdn" {
				wantRequests = 3
			} else if stage == "preferred-recovery" {
				wantRequests = 6
			}
			for index, read := range []func() (subtitles.Document, error){
				func() (subtitles.Document, error) { return service.Read(context.Background(), "BV17x411w7KC") },
				func() (subtitles.Document, error) {
					return service.ReadLanguage(context.Background(), "BV17x411w7KC", "zh-Hans")
				},
				func() (subtitles.Document, error) { return service.Read(context.Background(), "BV17x411w7KC") },
			} {
				doc, err := read()
				if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != http.StatusTooManyRequests || requests != wantRequests || len(fallbackCalls) != 0 {
					t.Fatalf("cooldown bypassed by composed reader: status=%q code=%d err=%v apiCalls=%d want=%d toolCalls=%d", doc.Status, doc.ErrorCode, err, requests, wantRequests, len(fallbackCalls))
				}
				if stage == "preferred-recovery" && index == 0 && (len(doc.Tracks) != 1 || doc.Tracks[0].Language != "ai-zh" || !doc.Tracks[0].Automatic || len(doc.Parts) != 1 || len(doc.Parts[0].Tracks) != 1) {
					t.Fatal("composed recovery restriction discarded a readable fallback", doc)
				}
			}
		})
	}
}

func TestBilibiliComposedToolRestrictionRemainsVisibleWithReadableFallback(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("POSIX process fixture")
	}
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			const id = "BV17x411w7KC"
			native := subtitles.Document{VideoID: id, Part: 1, Status: "none", Tracks: []subtitles.Track{}}
			if partial {
				track := subtitles.Track{Language: "ai-zh", Source: "ai", Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "readable native fallback"}}}
				native.Status, native.Tracks = "ai", []subtitles.Track{track}
				native.Languages = []subtitles.Language{{Language: "zh-Hans", Source: "cc", HasURL: true}, {Language: "ai-zh", Source: "ai", Automatic: true, HasURL: true}}
				native.Parts = []subtitles.Part{{CID: 11, Page: 1, Status: "ai", Languages: native.Languages, Tracks: native.Tracks}}
			}
			root := t.TempDir()
			exe := filepath.Join(root, "yt-dlp-restricted")
			logPath := filepath.Join(root, "calls")
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo fixture; exit 0; fi\nprintf 'read\\n' >> '%s'\nprintf 'ERROR: HTTP Error 429: Too Many Requests https://fixture.invalid/private-token\\n' >&2\nexit 1\n", logPath)
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			toolkit := tools.New(config.Config{YTDLPPath: exe, FFmpegPath: filepath.Join(root, "missing-ffmpeg")})
			service := subtitles.NewService(subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: toolkit})
			defer service.Close()
			doc, err := service.Read(context.Background(), id)
			if partial {
				if err != nil || doc.Status != "rate_limited" || doc.ErrorMessage == "" || len(doc.Tracks) != 1 || len(doc.Parts) != 1 || doc.Parts[0].Status != "rate_limited" {
					t.Fatalf("tool restriction hid partial failure or discarded readable captions: %+v %v", doc, err)
				}
			} else if !errors.Is(err, subtitles.ErrRestricted) || len(doc.Tracks) != 0 {
				t.Fatalf("tool restriction falsely confirmed caption absence: status=%q err=%v", doc.Status, err)
			}
			if strings.Contains(doc.ErrorMessage, "fixture.invalid") || strings.Contains(doc.ErrorMessage, "private-token") {
				t.Fatal("private process diagnostic reached subtitle document")
			}
			log, err := os.ReadFile(logPath)
			if err != nil || string(log) != "read\n" {
				t.Fatal("failed tool read repeated unexpectedly")
			}
		})
	}
}
