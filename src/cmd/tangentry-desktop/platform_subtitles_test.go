package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"tangentry/internal/adapters/platforms/bilibili"
	"tangentry/internal/subtitles"
)

type subtitleBridgeTransport func(*http.Request) (*http.Response, error)

func (f subtitleBridgeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

// Execute the exact generated bridge script without opening a native window or
// contacting a platform. The fetch stub checks the browser request boundary.
func executeSubtitleBridgeScript(t *testing.T, ctx context.Context, script string, status int, body string) (any, error) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable for the isolated subtitle bridge fixture")
	}
	input, err := json.Marshal(struct {
		Script string `json:"script"`
		Status int    `json:"status"`
		Body   string `json:"body"`
	}{script, status, body})
	if err != nil {
		t.Fatal("could not encode bridge fixture")
	}
	harness := `
const fixture=JSON.parse(require('fs').readFileSync(0,'utf8'));
global.location={origin:'https://www.bilibili.com'};
let calls=0;
global.fetch=async function(raw,options){
  calls++;
  if(raw!=='https://api.bilibili.com/x/player/wbi/v2?aid=11&cid=111' ||
     options.method!=='GET' || options.credentials!=='include' ||
     Object.keys(options.headers).length!==1 || options.headers.Accept!=='application/json' ||
     options.body!==undefined || !(options.signal instanceof AbortSignal))
    throw new Error('subtitle browser request boundary changed');
  const response=new Response(fixture.body,{status:fixture.status,headers:{'content-type':'application/json'}});
  Object.defineProperty(response,'url',{value:raw});
  return response;
};
const run=new (Object.getPrototypeOf(async function(){}).constructor)(fixture.script);
run().then(result=>{
  if(calls!==1)throw new Error('subtitle page fetch repeated');
  process.stdout.write(JSON.stringify(result));
}).catch(()=>{process.stderr.write('subtitle bridge fixture failed');process.exitCode=1;});`
	command := exec.CommandContext(ctx, node, "-e", harness)
	command.Stdin = strings.NewReader(string(input))
	output, err := command.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("subtitle bridge fixture execution failed")
	}
	var result any
	if json.Unmarshal(output, &result) != nil {
		t.Fatal("could not decode bridge fixture result")
	}
	return result, nil
}

func subtitleBridgeFixture(t *testing.T, language string, pageStatus, pageCode int) (*bilibili.Client, *platformPageBridge, *fixturePlatformWindow, map[string]int, *int, *int) {
	t.Helper()
	requests := map[string]int{}
	pageCalls, creations := new(int), new(int)
	client := bilibili.NewClient(&http.Client{Transport: subtitleBridgeTransport(func(request *http.Request) (*http.Response, error) {
		key := request.URL.Hostname() + request.URL.Path
		requests[key]++
		status, body := http.StatusOK, ""
		switch key {
		case "api.bilibili.com/x/web-interface/view":
			body = `{"code":0,"data":{"aid":11,"cid":111,"title":"Bridge fixture"}}`
		case "api.bilibili.com/x/player/wbi/v2":
			if request.URL.Query().Get("aid") != "11" || request.URL.Query().Get("cid") != "111" {
				t.Fatal("native caption request lost part identity")
			}
			body = fmt.Sprintf(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":%q,"is_ai_subtitle":true,"subtitle_url":"https://subtitle.hdslb.com/ai.json"},{"lan":%q,"subtitle_url":"https://subtitle.hdslb.com/stale.json"}]}}}`, language, language)
		case "subtitle.hdslb.com/stale.json":
			status = http.StatusForbidden
		case "subtitle.hdslb.com/ai.json":
			body = `{"body":[{"from":0,"to":1,"content":"readable native AI"}]}`
		case "subtitle.hdslb.com/fresh-1.json", "subtitle.hdslb.com/fresh-2.json":
			body = fmt.Sprintf(`{"body":[{"from":0,"to":1,"content":%q}]}`, fmt.Sprintf("fresh manual CC %d", *pageCalls))
		default:
			t.Fatal("unexpected native request after page caption recovery")
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})}, "")
	bridge, window := fixturePlatformBridge()
	bridge.createWindow = func(session *platformPageSession) (platformSessionWindow, error) {
		(*creations)++
		close(session.ready)
		return window, nil
	}
	window.load = func(origin string) error {
		if origin != "https://www.bilibili.com/" {
			return fmt.Errorf("subtitle bridge loaded outside its site origin")
		}
		return nil
	}
	window.eval = func(ctx context.Context, script string) (any, error) {
		if script == platformMediaBeginScript || script == platformMediaCleanupScript {
			return true, ctx.Err()
		}
		(*pageCalls)++
		body := fmt.Sprintf(`{"code":%d}`, pageCode)
		if pageCode == 0 {
			body = fmt.Sprintf(`{"code":0,"data":{"subtitle":{"subtitles":[{"lan":%q,"subtitle_url":"https://subtitle.hdslb.com/fresh-%d.json"}]}}}`, language, *pageCalls)
		}
		return executeSubtitleBridgeScript(t, ctx, script, pageStatus, body)
	}
	client.PageFetcher = bridge
	t.Cleanup(bridge.Close)
	return client, bridge, window, requests, pageCalls, creations
}

func TestBilibiliSubtitleBridgeRecoversCCBeforeRefreshAndReusesSession(t *testing.T) {
	for _, language := range []string{"zh-Hans", "en"} {
		for _, selected := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/selected=%t", language, selected), func(t *testing.T) {
				client, _, window, requests, pageCalls, creations := subtitleBridgeFixture(t, language, http.StatusOK, 0)
				service := subtitles.NewService(client)
				defer service.Close()
				for read := 1; read <= 2; read++ {
					var doc subtitles.Document
					var err error
					if selected {
						doc, err = service.ReadLanguage(context.Background(), "BV17x411w7KC", language)
					} else {
						doc, err = service.Read(context.Background(), "BV17x411w7KC")
					}
					if err != nil || doc.Status != "cc" || doc.ErrorCode != 0 || len(doc.Tracks) != 2 || doc.Tracks[0].Automatic || doc.Tracks[0].Source != "cc" || doc.Tracks[0].Language != language || doc.Tracks[0].Cues[0].Text != fmt.Sprintf("fresh manual CC %d", read) || !doc.Tracks[1].Automatic || doc.Tracks[1].Cues[0].Text != "readable native AI" {
						t.Fatalf("bridge did not recover fresh preferred captions on read %d: status=%s tracks=%d err=%v", read, doc.Status, len(doc.Tracks), err)
					}
					if len(doc.Parts) != 1 || doc.Parts[0].CID != 111 || doc.Parts[0].Status != "cc" || len(doc.Parts[0].Tracks) != 2 || *pageCalls != read || *creations != 1 || window.active.Load() != int32(read) || window.cleaned.Load() != int32(2*read) {
						t.Fatal("subtitle bridge repeated creation, fetch or evaluation")
					}
					for _, key := range []string{"api.bilibili.com/x/web-interface/view", "api.bilibili.com/x/player/wbi/v2", "subtitle.hdslb.com/stale.json", "subtitle.hdslb.com/ai.json"} {
						if requests[key] != read {
							t.Fatal("subtitle bridge repeated native metadata or a body within the same read")
						}
					}
					if requests[fmt.Sprintf("subtitle.hdslb.com/fresh-%d.json", read)] != 1 || len(requests) != 4+read {
						t.Fatal("subtitle bridge used a stale page body or unnecessary endpoint")
					}
				}
			})
		}
	}
}

func TestBilibiliSubtitleBridgeRestrictionRetainsAIAndStopsFurtherFetches(t *testing.T) {
	for _, test := range []struct {
		status int
		code   int
		want   int
	}{
		{http.StatusPreconditionFailed, 0, http.StatusPreconditionFailed},
		{http.StatusTooManyRequests, 0, http.StatusTooManyRequests},
		{http.StatusOK, -352, -352},
	} {
		t.Run(fmt.Sprint(test.want), func(t *testing.T) {
			client, _, window, requests, pageCalls, creations := subtitleBridgeFixture(t, "zh-Hans", test.status, test.code)
			service := subtitles.NewService(client)
			defer service.Close()
			doc, err := service.Read(context.Background(), "BV17x411w7KC")
			if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != test.want || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || doc.Tracks[0].Cues[0].Text != "readable native AI" || len(doc.Parts) != 1 || doc.Parts[0].Status != "rate_limited" {
				t.Fatal("page restriction discarded readable AI or became ordinary success")
			}
			doc, err = service.ReadLanguage(context.Background(), "BV17x411w7KC", "zh-Hans")
			if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != test.want || *pageCalls != 1 || *creations != 1 || len(requests) != 4 || window.active.Load() != 1 || window.cleaned.Load() != 2 {
				t.Fatal("cooldown repeated a browser or native request")
			}
			for _, count := range requests {
				if count != 1 {
					t.Fatal("page restriction retried native metadata or caption body")
				}
			}
		})
	}
}
