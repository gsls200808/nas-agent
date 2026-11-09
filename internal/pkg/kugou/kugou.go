// Package kugou 是酷狗歌词接口的轻量客户端，作为网易云之后的降级源。
// search 返回候选自带 duration（秒），按 ±5s 过滤；
// download 返回 base64 编码的 LRC 原文（含时间轴）。
package kugou

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const baseURL = "https://lyrics.kugou.com"

var httpCli = &http.Client{Timeout: 15 * time.Second}

var errNotFound = errors.New("not found")

// IsNotFound 判断是否未匹配到歌词
func IsNotFound(err error) bool { return errors.Is(err, errNotFound) }

// Candidate 搜索候选
type Candidate struct {
	ID        string `json:"id"`
	Song      string `json:"song"`
	Singer    string `json:"singer"`
	Duration  int    `json:"duration"` // 单位不统一：多数候选为毫秒，个别为秒
	AccessKey string `json:"accesskey"`
}

// durationSec 把候选时长归一化为秒（接口在不同候选上会返回毫秒或秒）。
// 返回 0 表示时长无法判定（异常值），由 pickBest 忽略时长过滤，
// 避免类似 14994 这种无意义数值把正常候选全部误杀。
func (c Candidate) durationSec() int {
	d := c.Duration
	if d <= 0 {
		return 0
	}
	if d > 10000 { // 超过 1 万必然是毫秒（3 小时以上的歌不存在）
		d /= 1000
	}
	if d < 30 || d > 10800 {
		return 0
	}
	return d
}

type searchResp struct {
	Candidates []Candidate `json:"candidates"`
}

// Find 搜索并取回 LRC 文本。duration > 0 时只接受 ±5s 内的候选。
func Find(title, artist string, duration int) (string, error) {
	kw := strings.TrimSpace(title)
	if a := strings.TrimSpace(artist); a != "" {
		kw += " " + a
	}
	var sr searchResp
	// 注意 1：必须带上 duration/hash 参数（空值即可），否则该接口返回 0 条候选
	// 注意 2：空格必须编码为 %20，用 url.QueryEscape 产生的 + 不被该接口识别
	u := fmt.Sprintf("%s/search?ver=1&man=yes&client=pc&keyword=%s&duration=&hash=",
		baseURL, escapeKeyword(kw))
	if err := getJSON(u, &sr); err != nil {
		return "", err
	}
	best := pickBest(sr.Candidates, title, artist, duration)
	if best == nil {
		return "", errNotFound
	}
	return fetchLRC(best.ID, best.AccessKey)
}

// pickBest 挑歌名/歌手一致且时长最接近的候选。
// 该接口的 song/singer 字段偶有错位，因此两个字段任意一个等于歌名都接受。
func pickBest(list []Candidate, title, artist string, duration int) *Candidate {
	var best *Candidate
	bestDiff := int64(1 << 62)
	for i := range list {
		c := &list[i]
		song, singer := strings.TrimSpace(c.Song), strings.TrimSpace(c.Singer)
		titleMatch := strings.EqualFold(song, strings.TrimSpace(title)) ||
			strings.EqualFold(singer, strings.TrimSpace(title))
		if !titleMatch {
			continue
		}
		if artist != "" {
			other := singer
			if strings.EqualFold(singer, strings.TrimSpace(title)) {
				other = song
			}
			if !containsFold(other, artist) {
				continue
			}
		}
		if duration <= 0 {
			return c
		}
		ds := c.durationSec()
		if ds == 0 {
			// 候选时长不可信：接受但优先级最低，有准确时长的候选会覆盖它
			if best == nil {
				best = c
			}
			continue
		}
		diff := int64(ds) - int64(duration)
		if diff < 0 {
			diff = -diff
		}
		// ±5s：本地音频与平台标注常有几秒差异（片头静音/编码补齐），±2s 会漏配
		if diff <= 5 && diff < bestDiff {
			best, bestDiff = c, diff
		}
	}
	return best
}

// escapeKeyword 以 %20 编码空格（url.QueryEscape 产生 +，酷狗不识别为空格）
func escapeKeyword(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// containsFold 不区分大小写的包含判断（空串不算匹配）
func containsFold(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return strings.Contains(strings.ToLower(a), strings.ToLower(b))
}

// downloadResp 歌词下载响应（content 为 base64）
type downloadResp struct {
	Content string `json:"content"`
	Fmt     string `json:"fmt"`
}

// fetchLRC 按候选 ID + accesskey 下载 LRC 原文
func fetchLRC(id, accessKey string) (string, error) {
	var dr downloadResp
	u := fmt.Sprintf("%s/download?ver=1&client=pc&id=%s&accesskey=%s&fmt=lrc&charset=utf8",
		baseURL, url.QueryEscape(id), url.QueryEscape(accessKey))
	if err := getJSON(u, &dr); err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(dr.Content))
	if err != nil {
		return "", fmt.Errorf("kugou: base64 decode: %w", err)
	}
	content := strings.TrimSpace(string(raw))
	if content == "" {
		return "", errNotFound
	}
	return content, nil
}

// getJSON 发起 GET 并解析 JSON
func getJSON(u string, out any) error {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64)")
	req.Header.Set("Accept", "*/*")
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
		return fmt.Errorf("kugou: status %d: %s", resp.StatusCode, string(buf))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
