// Package lrclib 是 LRCLIB（https://lrclib.net）歌词 API 的轻量客户端。
// /api/get 支持按 track+artist+duration（±2 秒内才算匹配）精确获取，
// 避免只靠歌名拿到剪辑版/现场版的错误歌词。
package lrclib

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const baseURL = "https://lrclib.net"

var httpCli = &http.Client{Timeout: 15 * time.Second}

// Track LRCLIB 返回的一首曲目
type Track struct {
	TrackName    string  `json:"trackName"`
	ArtistName   string  `json:"artistName"`
	Duration     float64 `json:"duration"`
	Instrumental bool    `json:"instrumental"`
	PlainLyrics  string  `json:"plainLyrics"`
	SyncedLyrics string  `json:"syncedLyrics"` // LRC 格式（带时间轴）
}

// notFound 404 专用哨兵错误
var errNotFound = fmt.Errorf("not found")

// IsNotFound 判断是否未匹配到歌词
func IsNotFound(err error) bool { return err == errNotFound }

// Get 精确匹配：歌名 + 歌手 + 时长（秒）。未匹配返回 IsNotFound 错误。
func Get(track, artist string, duration int) (*Track, error) {
	q := url.Values{}
	q.Set("track_name", track)
	if artist != "" {
		q.Set("artist_name", artist)
	}
	if duration > 0 {
		q.Set("duration", strconv.Itoa(duration))
	}
	var t Track
	if err := getJSON("/api/get?"+q.Encode(), &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// Search 模糊搜索（/api/search），在结果中挑歌名一致（不区分大小写）且
// 时长最接近（±5s 内）的一首；duration <= 0 时不按时长过滤。
// 歌名不一致的结果一律跳过：模糊搜索可能混入同歌手的其他歌，
// 宁缺毋滥，避免给歌曲配上错误歌词。
func Search(track, artist string, duration int) (*Track, error) {
	q := url.Values{}
	q.Set("track_name", track)
	if artist != "" {
		q.Set("artist_name", artist)
	}
	var list []Track
	if err := getJSON("/api/search?"+q.Encode(), &list); err != nil {
		return nil, err
	}
	var best *Track
	bestDiff := int64(1 << 62)
	for i := range list {
		t := &list[i]
		if !strings.EqualFold(strings.TrimSpace(t.TrackName), strings.TrimSpace(track)) {
			continue
		}
		if t.SyncedLyrics == "" && t.PlainLyrics == "" {
			continue
		}
		if duration <= 0 {
			return t, nil
		}
		diff := int64(t.Duration) - int64(duration)
		if diff < 0 {
			diff = -diff
		}
		// ±5s：本地音频与平台标注常有几秒差异（片头静音/编码补齐），±2s 会漏配
		if diff <= 5 && diff < bestDiff {
			best, bestDiff = t, diff
		}
	}
	if best == nil {
		return nil, errNotFound
	}
	return best, nil
}

// statusError HTTP 非 200 错误，保留状态码用于判断是否可重试
type statusError struct {
	code int
	body string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("lrclib: status %d: %s", e.code, e.body)
}

// getJSON 发起 GET 并解析 JSON；404 归一化为 errNotFound；5xx 自动重试一次（接口偶发过载）
func getJSON(path string, out any) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(1500 * time.Millisecond)
		}
		err = doGetJSON(path, out)
		var se *statusError
		if err == nil || IsNotFound(err) || !errors.As(err, &se) || se.code < 500 {
			return err
		}
	}
	return err
}

// doGetJSON 单次请求
func doGetJSON(path string, out any) error {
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
		return &statusError{code: resp.StatusCode, body: string(buf)}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
