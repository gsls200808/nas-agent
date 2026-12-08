// Package itunes 使用 Apple 公开的 iTunes Search API 按歌名/歌手匹配歌曲封面。
// 接口无需 API Key；返回的 artworkUrl100 可替换为 600x600 获取更高分辨率封面。
package itunes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const searchURL = "https://itunes.apple.com/search"

var errNotFound = errors.New("not found")

// IsNotFound 判断是否未匹配到歌曲
func IsNotFound(err error) bool { return errors.Is(err, errNotFound) }

var httpCli = &http.Client{Timeout: 15 * time.Second}

// Result iTunes 搜索结果条目
type Result struct {
	TrackName       string `json:"trackName"`
	ArtistName      string `json:"artistName"`
	CollectionName  string `json:"collectionName"`
	ArtworkURL100   string `json:"artworkUrl100"`
	TrackTimeMillis int64  `json:"trackTimeMillis"`
}

type searchResp struct {
	ResultCount int      `json:"resultCount"`
	Results     []Result `json:"results"`
}

// Find 搜索封面图 URL。歌名须完全一致（不区分大小写），歌手名互相包含即算匹配；
// duration > 0 时只接受 ±5s 内的版本，避免拿到 Live/剪辑版的错误封面。
func Find(title, artist string, duration int) (string, error) {
	term := strings.TrimSpace(title)
	if a := strings.TrimSpace(artist); a != "" {
		term += " " + a
	}
	q := url.Values{}
	q.Set("term", term)
	q.Set("entity", "song")
	q.Set("limit", "25")
	q.Set("country", "CN")

	req, err := http.NewRequest(http.MethodGet, searchURL+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "nas-agent cover-matcher (self-hosted)")
	resp, err := httpCli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return "", fmt.Errorf("itunes: status %d: %s", resp.StatusCode, string(buf))
	}
	var sr searchResp
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		return "", err
	}
	title = strings.TrimSpace(title)
	for i := range sr.Results {
		r := &sr.Results[i]
		if !strings.EqualFold(strings.TrimSpace(r.TrackName), title) {
			continue
		}
		if artist != "" && !artistMatch(r.ArtistName, artist) {
			continue
		}
		if duration > 0 {
			diff := r.TrackTimeMillis/1000 - int64(duration)
			if diff < 0 {
				diff = -diff
			}
			if diff > 5 {
				continue
			}
		}
		if r.ArtworkURL100 == "" {
			continue
		}
		return largeArtwork(r.ArtworkURL100), nil
	}
	return "", errNotFound
}

// largeArtwork 把 100x100 缩略图地址升级为 600x600
func largeArtwork(u string) string {
	return strings.Replace(u, "100x100bb", "600x600bb", 1)
}

// artistMatch 歌手名互相包含即算匹配（兼容「陈奕迅」「陈奕迅 feat. XX」等写法）
func artistMatch(name, artist string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	artist = strings.ToLower(strings.TrimSpace(artist))
	if name == "" || artist == "" {
		return false
	}
	return strings.Contains(name, artist) || strings.Contains(artist, name)
}
