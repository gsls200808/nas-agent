// Package megalobiz 是 Megalobiz（https://megalobiz.com）歌词 API 的轻量客户端，
// 作为 LRCLIB 的降级备选：同样支持 duration（秒）筛选版本（±2s 规则）。
// 注意：其 search 接口标题匹配较模糊（会返回同歌手的其他歌），调用方需自行校验标题。
package megalobiz

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const baseURL = "https://api.megalobiz.com"

var httpCli = &http.Client{Timeout: 15 * time.Second}

// 匿名额度 30 次/分钟：所有请求全局限速，间隔 ≥2.1s，避免触发 429
var (
	rateMu   sync.Mutex
	lastCall time.Time
)

func throttle() {
	rateMu.Lock()
	defer rateMu.Unlock()
	if d := time.Since(lastCall); d < 2100*time.Millisecond {
		time.Sleep(2100*time.Millisecond - d)
	}
	lastCall = time.Now()
}

// notFound 未匹配到歌词的哨兵错误
var errNotFound = fmt.Errorf("not found")

// IsNotFound 判断是否未匹配到歌词
func IsNotFound(err error) bool { return err == errNotFound }

// Result 搜索候选
type Result struct {
	ID       int64   `json:"id"`
	Title    string  `json:"title"`
	Artist   string  `json:"artist"`
	Duration float64 `json:"duration"`
	Score    float64 `json:"score"`
}

type searchResp struct {
	Count   int      `json:"count"`
	Results []Result `json:"results"`
}

// Find 搜索最佳候选并取回 LRC 原文。
// duration > 0 时只接受时长 ±2s 内的候选（与 LRCLIB 规则一致）。
// 未匹配返回 IsNotFound 错误。
func Find(title, artist string, duration int) (string, error) {
	q := url.Values{}
	q.Set("title", title)
	if artist != "" {
		q.Set("artist", artist)
	}
	if duration > 0 {
		q.Set("duration", strconv.Itoa(duration))
	}
	var sr searchResp
	if err := getJSON("/api/public/v1/search?"+q.Encode(), &sr); err != nil {
		return "", err
	}
	best := pickBest(sr.Results, title, artist, duration)
	if best == nil {
		return "", errNotFound
	}
	return fetchLRC(best.ID)
}

// pickBest 在候选中挑最佳：标题必须一致（接口模糊匹配会混入其他歌），
// 双方都有歌手时歌手也必须一致；有时长要求时过滤 ±2s。
// 通过过滤的候选里按 score 最高、时长差最小排序。
func pickBest(results []Result, title, artist string, duration int) *Result {
	var best *Result
	bestDiff := int64(1 << 62)
	for i := range results {
		r := &results[i]
		if !strings.EqualFold(strings.TrimSpace(r.Title), strings.TrimSpace(title)) {
			continue
		}
		if artist != "" && r.Artist != "" &&
			!strings.EqualFold(strings.TrimSpace(r.Artist), strings.TrimSpace(artist)) {
			continue
		}
		var diff int64
		if duration > 0 {
			d := int64(r.Duration) - int64(duration)
			if d < 0 {
				d = -d
			}
			if d > 2 {
				continue
			}
			diff = d
		}
		if best == nil || r.Score > best.Score || (r.Score == best.Score && diff < bestDiff) {
			best, bestDiff = r, diff
		}
	}
	return best
}

// fetchLRC 按 ID 取 LRC 原文（text/plain）
func fetchLRC(id int64) (string, error) {
	throttle()
	resp, err := httpCli.Get(baseURL + "/api/public/v1/lrc/" + strconv.FormatInt(id, 10) + "?format=lrc")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("megalobiz: lrc status %d", resp.StatusCode)
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	content := strings.TrimSpace(string(buf))
	if content == "" {
		return "", errNotFound
	}
	return content, nil
}

// getJSON 发起 GET 并解析 JSON
func getJSON(path string, out any) error {
	throttle()
	req, err := http.NewRequest("GET", baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "nas-agent lyrics-matcher (self-hosted)")
	resp, err := httpCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("megalobiz: status %d: %s", resp.StatusCode, string(buf))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
