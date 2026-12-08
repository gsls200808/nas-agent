// Package netease 是网易云音乐歌词接口的轻量客户端，作为 LRCLIB 之后的降级源。
// 中文曲库覆盖远好于海外站点；搜索结果的 duration 单位是毫秒，
// 过滤后按 ±5s 规则与本地音频时长比对，避免拿到 Live/剪辑版歌词。
package netease

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const baseURL = "https://music.163.com"

var httpCli = &http.Client{Timeout: 15 * time.Second}

// browserUA 必须是完整的浏览器 UA：实测简陋 UA（Mozilla/5.0 ...）连续请求会被
// 网易云风控，HTTP 仍 200 但 body 返回 code 405/406，表现为"搜不到任何歌"。
const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

var errNotFound = errors.New("not found")

// IsNotFound 判断是否未匹配到歌词
func IsNotFound(err error) bool { return errors.Is(err, errNotFound) }

// 全局限速：批量匹配时网易云请求密度过高会触发 IP 级风控（body code 405/406）
var (
	rateMu   sync.Mutex
	lastCall time.Time
)

const minInterval = 800 * time.Millisecond

func throttle() {
	rateMu.Lock()
	defer rateMu.Unlock()
	if d := time.Since(lastCall); d < minInterval {
		time.Sleep(minInterval - d)
	}
	lastCall = time.Now()
}

// Song 搜索结果条目
type Song struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Duration int64  `json:"duration"` // 毫秒
	Artists  []struct {
		Name string `json:"name"`
	} `json:"artists"`
	Album struct {
		PicUrl string `json:"picUrl"`
	} `json:"album"`
}

type searchResp struct {
	Code   int `json:"code"`
	Result struct {
		Songs []Song `json:"songs"`
	} `json:"result"`
}

type lyricResp struct {
	Code int `json:"code"`
	Lrc  struct {
		Lyric string `json:"lyric"`
	} `json:"lrc"`
}

// Find 搜索并取回歌词。duration > 0 时只接受 ±5s 内的结果。
// 歌名必须完全一致（不区分大小写），避免搜到同歌手的其他歌。
func Find(title, artist string, duration int) (string, error) {
	song, err := searchSong(title, artist, duration)
	if err != nil {
		return "", err
	}
	return fetchLyric(song.ID)
}

// FindCover 按歌名 + 歌手搜索并返回专辑封面 URL（未收录返回 IsNotFound 错误）。
// 复用歌词搜索的限速与风控退避，避免批量匹配时触发网易云风控。
func FindCover(title, artist string, duration int) (string, error) {
	song, err := searchSong(title, artist, duration)
	if err != nil {
		return "", err
	}
	if u := normalizeCoverURL(song.Album.PicUrl); u != "" {
		return u, nil
	}
	// 部分搜索接口不带 picUrl，按歌曲 ID 补查详情
	var detail struct {
		Code  int `json:"code"`
		Songs []struct {
			Album struct {
				PicUrl string `json:"picUrl"`
			} `json:"album"`
		} `json:"songs"`
	}
	u := fmt.Sprintf("%s/api/song/detail?ids=%%5B%d%%5D", baseURL, song.ID)
	if err := getJSON(u, &detail); err != nil {
		return "", err
	}
	if detail.Code == 200 && len(detail.Songs) > 0 {
		if pic := normalizeCoverURL(detail.Songs[0].Album.PicUrl); pic != "" {
			return pic, nil
		}
	}
	return "", errNotFound
}

// normalizeCoverURL 网易云封面地址常以 // 开头，补上 https 协议
func normalizeCoverURL(u string) string {
	u = strings.TrimSpace(u)
	if strings.HasPrefix(u, "//") {
		return "https:" + u
	}
	return u
}

// searchSong 搜索并按「歌名一致 + 歌手匹配 + 时长 ±5s」挑出最合适的歌曲
func searchSong(title, artist string, duration int) (*Song, error) {
	kw := strings.TrimSpace(title)
	if a := strings.TrimSpace(artist); a != "" {
		kw += " " + a
	}
	var sr searchResp
	u := fmt.Sprintf("%s/api/search/get/web?s=%s&type=1&limit=10", baseURL, url.QueryEscape(kw))
	// 风控响应 HTTP 仍是 200，但 body 里 code 为 405/406；这是限流而非"未收录"，
	// 必须显式检查并退避重试，否则会被当成"这首歌没搜到"而静默降级
	for attempt := 0; attempt <= 2; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
		}
		sr = searchResp{}
		if err := getJSON(u, &sr); err != nil {
			return nil, err
		}
		if sr.Code == 405 || sr.Code == 406 {
			continue // 限流：退避后重试
		}
		break
	}
	if sr.Code != 200 {
		return nil, fmt.Errorf("netease: search rejected, code %d", sr.Code)
	}
	var best *Song
	bestDiff := int64(1 << 62)
	for i := range sr.Result.Songs {
		s := &sr.Result.Songs[i]
		if !strings.EqualFold(strings.TrimSpace(s.Name), strings.TrimSpace(title)) {
			continue
		}
		if artist != "" && !artistMatch(s.Artists, artist) {
			continue
		}
		if duration <= 0 {
			best = s
			break
		}
		diff := int64(s.Duration/1000) - int64(duration)
		if diff < 0 {
			diff = -diff
		}
		// ±5s：本地音频与平台标注常有几秒差异（片头静音/编码补齐），±2s 会漏配
		if diff <= 5 && diff < bestDiff {
			best, bestDiff = s, diff
		}
	}
	if best == nil {
		return nil, errNotFound
	}
	return best, nil
}

// artistMatch 任一歌手名与目标歌手互为包含即算匹配（兼容「陈奕迅」「韩红&陈奕迅」等写法）
func artistMatch(artists []struct {
	Name string `json:"name"`
}, artist string) bool {
	artist = strings.TrimSpace(artist)
	if artist == "" {
		return true
	}
	for _, a := range artists {
		name := strings.TrimSpace(a.Name)
		if name == "" {
			continue
		}
		if strings.Contains(strings.ToLower(name), strings.ToLower(artist)) ||
			strings.Contains(strings.ToLower(artist), strings.ToLower(name)) {
			return true
		}
	}
	return false
}

// fetchLyric 按歌曲 ID 取 LRC（lv=-1 表示包含完整时间轴歌词）
func fetchLyric(id int64) (string, error) {
	var lr lyricResp
	u := fmt.Sprintf("%s/api/song/lyric?id=%d&lv=-1&kv=-1&tv=-1", baseURL, id)
	if err := getJSON(u, &lr); err != nil {
		return "", err
	}
	content := strings.TrimSpace(lr.Lrc.Lyric)
	if lr.Code != 200 {
		return "", fmt.Errorf("netease: lyric rejected, code %d", lr.Code)
	}
	if content == "" {
		return "", errNotFound
	}
	return content, nil
}

// getJSON 发起 GET 并解析 JSON（带 Referer/UA，接口对来源有一定校验）
func getJSON(u string, out any) error {
	throttle()
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Referer", "https://music.163.com/")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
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
		return fmt.Errorf("netease: status %d: %s", resp.StatusCode, string(buf))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
