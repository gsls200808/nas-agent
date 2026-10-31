// Package lrclib 是 LRCLIB（https://lrclib.net）歌词 API 的轻量客户端。
// /api/get 支持按 track+artist+duration（±2 秒内才算匹配）精确获取，
// 避免只靠歌名拿到剪辑版/现场版的错误歌词。
package lrclib

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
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

// Search 模糊搜索（/api/search），在结果中挑时长最接近（±2s 内）且有歌词的一首。
// duration <= 0 时不按时长过滤，直接取第一首带歌词的。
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
		if diff <= 2 && diff < bestDiff {
			best, bestDiff = t, diff
		}
	}
	if best == nil {
		return nil, errNotFound
	}
	return best, nil
}

// getJSON 发起 GET 并解析 JSON；404 归一化为 errNotFound
func getJSON(path string, out any) error {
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
		return fmt.Errorf("lrclib: status %d: %s", resp.StatusCode, string(buf))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
