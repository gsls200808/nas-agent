// Package qqmusic 是 QQ 音乐歌词接口的轻量客户端。
// 搜索走 search_for_qq_cp（返回 songname/songmid/interval/singer，interval 为秒），
// 歌词走 fcg_query_lyric_new（返回带时间轴的标准 LRC）。
// QQ 音乐持有周杰伦等独家版权，可覆盖网易云/酷狗因版权下架而搜不到的歌曲。
package qqmusic

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	searchURL = "https://c.y.qq.com/soso/fcgi-bin/search_for_qq_cp"
	lyricURL  = "https://c.y.qq.com/lyric/fcgi-bin/fcg_query_lyric_new.fcg"
	browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

var httpCli = &http.Client{Timeout: 15 * time.Second}

var errNotFound = errors.New("not found")

// IsNotFound 判断是否未匹配到歌词
func IsNotFound(err error) bool { return errors.Is(err, errNotFound) }

// 全局限速，避免批量匹配时请求过密被风控
var (
	rateMu   sync.Mutex
	lastCall time.Time
)

const minInterval = 600 * time.Millisecond

const (
	// durationTolerance 时长容差（秒）：本地音频与平台标注常有几秒差异
	//（片头静音、编码尾部补齐），±2s 会漏掉《军港之夜》这类 287s vs 283s 的情况
	durationTolerance = 5
	// aliasTolerance 别名兜底时的容差（秒）：此时只剩歌手 + 时长两个约束，
	// 收紧到 ±2s 降低误配到同歌手其他歌曲的风险
	aliasTolerance = 2
	// searchLimit 搜索条数：歌名搜索取 30 条，便于覆盖同名/多版本；
	// 歌手搜索时同一歌手的歌也可能排到 30 名之外
	searchLimit = 30
)

func throttle() {
	rateMu.Lock()
	defer rateMu.Unlock()
	if d := time.Since(lastCall); d < minInterval {
		time.Sleep(minInterval - d)
	}
	lastCall = time.Now()
}

// Singer 歌手
type Singer struct {
	Name string `json:"name"`
}

// Song 搜索结果中的一首歌
type Song struct {
	SongName string   `json:"songname"`
	SongMid  string   `json:"songmid"`
	Interval int      `json:"interval"` // 时长（秒）
	Singer   []Singer `json:"singer"`
}

type searchResp struct {
	Code int `json:"code"`
	Data struct {
		Song struct {
			List []Song `json:"list"`
		} `json:"song"`
	} `json:"data"`
}

type lyricResp struct {
	RetCode int    `json:"retcode"`
	Lyric   string `json:"lyric"`
}

// lrcTimeTag 匹配 LRC 时间轴标签；QQ 对纯音乐返回「此歌曲为没有填词的纯音乐」占位文本，
// 这类内容没有时间轴，必须在包内丢弃，否则会被当成命中而阻断别名兜底
var lrcTimeTag = regexp.MustCompile(`\[\d{2}:\d{2}(\.\d+)?\]`)

// Find 按歌名 + 歌手 + 时长（秒）查找歌词。未匹配返回 IsNotFound 错误。
func Find(title, artist string, duration int) (string, error) {
	kw := strings.TrimSpace(title)
	if artist != "" {
		kw += " " + artist
	}
	songs, err := search(kw, searchLimit)
	if err != nil {
		return "", err
	}
	best := pickBest(songs, title, artist, duration)
	if best != nil {
		lrc, lerr := fetchLyric(best.SongMid)
		if lerr == nil && lrcTimeTag.MatchString(lrc) {
			return lrc, nil
		}
		if lerr != nil && !IsNotFound(lerr) {
			return "", lerr
		}
		// 命中的是纯音乐占位文本（「此歌曲为没有填词的纯音乐」）等无时间轴内容，
		// 不直接返回，继续走别名兜底
	}
	if artist == "" || duration <= 0 {
		return "", errNotFound
	}
	// 别名兜底：不同平台歌名可能完全不同（《女驸马》在 QQ 音乐叫《黄梅戏》），
	// 歌名搜不到时改用歌手搜索，再按「歌手 + 时长」定位
	list, aerr := search(artist, searchLimit)
	if aerr != nil {
		return "", aerr
	}
	for _, c := range aliasCandidates(list, artist, duration, best) {
		lrc, lerr := fetchLyric(c.SongMid)
		if lerr != nil && !IsNotFound(lerr) {
			return "", lerr
		}
		if lerr == nil && lrcTimeTag.MatchString(lrc) {
			return lrc, nil
		}
	}
	return "", errNotFound
}

func search(keyword string, n int) ([]Song, error) {
	u := fmt.Sprintf("%s?w=%s&format=json&n=%d&p=1", searchURL, url.QueryEscape(keyword), n)
	var sr searchResp
	if err := getJSON(u, &sr); err != nil {
		return nil, err
	}
	if sr.Code != 0 {
		return nil, fmt.Errorf("qqmusic: search rejected, code %d", sr.Code)
	}
	return sr.Data.Song.List, nil
}

// pickBest 两级匹配：先挑歌名+歌手一致且时长 ±5s 的候选；
// 歌手名对不上时（本地「程jiajia」vs 平台「程佳佳」），退而只按「歌名 + 时长」判定，
// 仅在解析出有效时长时才启用——歌名 + 时长已双重约束，误配风险低。
// QQ 的歌曲名常带后缀（如「劲歌. 金曲2 (情歌王)」「小苹果（宣传曲）」），
// 因此标题比较采用"去括号后相等或包含"。
func pickBest(list []Song, title, artist string, duration int) *Song {
	best, fallback := scanByTitle(list, title, artist, duration)
	if best != nil {
		return best
	}
	if fallback != nil {
		return fallback
	}
	if artist != "" && duration > 0 {
		if b, _ := scanByTitle(list, title, "", duration); b != nil {
			return b
		}
	}
	return nil
}

// scanByTitle 按「歌名(+歌手) + 时长」筛选，返回时长最接近容差的候选；
// 无时长匹配时返回时长未知（interval<=0）的候选作为最低优先级 fallback。
func scanByTitle(list []Song, title, artist string, duration int) (best, fallback *Song) {
	bestDiff := int64(1 << 62)
	for i := range list {
		s := &list[i]
		if s.SongMid == "" || !titleMatch(s.SongName, title) {
			continue
		}
		if artist != "" && !artistMatch(s.Singer, artist) {
			continue
		}
		if duration <= 0 {
			return s, nil
		}
		if s.Interval <= 0 {
			if fallback == nil {
				fallback = s
			}
			continue
		}
		diff := int64(s.Interval) - int64(duration)
		if diff < 0 {
			diff = -diff
		}
		if diff <= durationTolerance && diff < bestDiff {
			best, bestDiff = s, diff
		}
	}
	return best, fallback
}

// maxAliasAttempts 别名兜底时最多抓取几首候选歌词，避免为一个歌名不明的歌曲
// 连续请求过多资源
const maxAliasAttempts = 3

// aliasCandidates 返回「歌手 + 时长 ±2s」定位到的候选，按「原名优先、时长接近」排序。
// 歌名完全不同时只剩歌手与时长两个约束，若把 Live/Remix 等版本排在前面，
// 很容易拿到现场版/改编版歌词；版本名都带括号后缀，因此带括号的一律靠后。
func aliasCandidates(list []Song, artist string, duration int, exclude *Song) []Song {
	type cand struct {
		song Song
		ver  int // 0 原名，1 带括号后缀的版本
		diff int64
	}
	var cs []cand
	for i := range list {
		s := list[i]
		if s.SongMid == "" || s.Interval <= 0 || !artistMatch(s.Singer, artist) {
			continue
		}
		if exclude != nil && s.SongMid == exclude.SongMid {
			continue
		}
		diff := int64(s.Interval) - int64(duration)
		if diff < 0 {
			diff = -diff
		}
		if diff > aliasTolerance {
			continue
		}
		v := 0
		if bracketRe.MatchString(s.SongName) {
			v = 1
		}
		cs = append(cs, cand{song: s, ver: v, diff: diff})
	}
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].ver != cs[j].ver {
			return cs[i].ver < cs[j].ver
		}
		return cs[i].diff < cs[j].diff
	})
	if len(cs) > maxAliasAttempts {
		cs = cs[:maxAliasAttempts]
	}
	out := make([]Song, len(cs))
	for i := range cs {
		out[i] = cs[i].song
	}
	return out
}

var bracketRe = regexp.MustCompile(`[\(（\[【][^\)）\]】]*[\)）\]】]`)

// normTitle 去掉括号后缀、&nbsp; 和空白并转小写，便于比较命名差异
func normTitle(s string) string {
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	s = bracketRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "\u3000", "")
	return strings.ToLower(strings.TrimSpace(s))
}

func titleMatch(cand, target string) bool {
	c, t := normTitle(cand), normTitle(target)
	if c == "" || t == "" {
		return false
	}
	if c == t {
		return true
	}
	// 包含匹配：处理「劲歌. 金曲2 (情歌王)」这类官方命名
	if strings.Contains(c, t) && len([]rune(c))-len([]rune(t)) <= 12 {
		return true
	}
	return false
}

func normArtist(s string) string {
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "\u3000", "")
	return strings.ToLower(strings.TrimSpace(s))
}

func artistMatch(singers []Singer, artist string) bool {
	a := normArtist(artist)
	if a == "" {
		return true
	}
	for _, s := range singers {
		n := normArtist(s.Name)
		if n == "" {
			continue
		}
		if strings.Contains(n, a) || strings.Contains(a, n) {
			return true
		}
	}
	return false
}

func fetchLyric(mid string) (string, error) {
	u := fmt.Sprintf("%s?songmid=%s&format=json&nobase64=1&g_tk=5381", lyricURL, url.QueryEscape(mid))
	var lr lyricResp
	if err := getJSON(u, &lr); err != nil {
		return "", err
	}
	if lr.RetCode != 0 {
		return "", fmt.Errorf("qqmusic: lyric rejected, code %d", lr.RetCode)
	}
	content := strings.TrimSpace(lr.Lyric)
	if content == "" {
		return "", errNotFound
	}
	return content, nil
}

func getJSON(u string, out any) error {
	throttle()
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Referer", "https://y.qq.com/")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	resp, err := httpCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("qqmusic: status %d: %s", resp.StatusCode, string(buf))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
