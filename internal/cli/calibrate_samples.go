package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// sampleText is one text to measure and where it came from.
type sampleText struct {
	kind      string // what it is, for the report: log/system, file/go, synthetic/emoji
	source    string // the file or request it was cut from
	text      string
	synthetic bool
}

// The sizes of a measured text: big enough that the few tokens a measurement
// can be off by do not matter, small enough that the probe goes to Quick in
// one frame (the gateway stages a longer system prompt over several).
const (
	minSampleBytes = 600
	minWindowBytes = 1500
	maxSampleBytes = 12000
	maxFileBytes   = 4 << 20
	maxLogLine     = 32 << 20
)

// sampleExtensions are the files a -samples directory contributes.
var sampleExtensions = map[string]bool{
	".go": true, ".py": true, ".js": true, ".jsx": true, ".mjs": true, ".ts": true, ".tsx": true, ".java": true,
	".kt": true, ".rs": true, ".c": true, ".h": true, ".cc": true, ".cpp": true, ".cs": true, ".rb": true,
	".php": true, ".swift": true, ".sh": true, ".sql": true, ".html": true, ".css": true, ".scss": true,
	".vue": true, ".md": true, ".txt": true, ".rst": true, ".json": true, ".yaml": true, ".yml": true,
	".toml": true, ".xml": true, ".csv": true, ".log": true, ".diff": true, ".patch": true,
}

// logSamples reads texts from the request log's content files, newest first,
// until it has limit of them: system prompts, user and assistant text, tool
// calls and tool results.
func logSamples(dir string, rng *rand.Rand, limit int) ([]sampleText, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return filepath.SkipAll
			}
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".content.jsonl") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Session files are named by the time they opened.
	slices.Sort(files)
	slices.Reverse(files)
	seen := map[[32]byte]bool{}
	var out []sampleText
	add := func(kind, source, text string) {
		if len(text) < minSampleBytes || strings.HasPrefix(text, probeOpen) || text == probeQuestion {
			return
		}
		text = window(text, rng)
		if sum := sha256.Sum256([]byte(text)); !seen[sum] {
			seen[sum] = true
			out = append(out, sampleText{kind: kindOf(kind, text), source: source, text: text})
		}
	}
	for _, path := range files {
		if len(out) >= limit {
			break
		}
		if err := readLogFile(path, add); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readLogFile hands each text of one content file to add.
func readLogFile(path string, add func(kind, source, text string)) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 && len(line) <= maxLogLine {
			var entry struct {
				Type   string `json:"type"`
				Req    string `json:"req"`
				Role   string `json:"role"`
				Text   string `json:"text"`
				Blocks []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"blocks"`
			}
			if json.Unmarshal(line, &entry) == nil {
				switch entry.Type {
				case "system":
					add("log/system", filepath.Base(path), entry.Text)
				case "message":
					for _, block := range entry.Blocks {
						kind := "log/" + entry.Role
						switch block.Type {
						case "tool_use":
							kind = "log/tool_call"
						case "tool_result":
							kind = "log/tool_result"
						case "text":
						default:
							continue
						}
						add(kind, entry.Req, block.Text)
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// fileSamples cuts one text out of the file at path, or out of each source
// or document file under the directory at path.
func fileSamples(path string, rng *rand.Rand) ([]sampleText, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	var out []sampleText
	add := func(file string) {
		data, err := os.ReadFile(file)
		if err != nil || len(data) < minSampleBytes || len(data) > maxFileBytes || !utf8.Valid(data) || slices.Contains(data, 0) {
			return
		}
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(file), "."))
		if ext == "" {
			ext = "text"
		}
		text := window(string(data), rng)
		out = append(out, sampleText{kind: kindOf("file/"+ext, text), source: file, text: text})
	}
	if !info.IsDir() {
		add(path)
		return out, nil
	}
	err = filepath.WalkDir(path, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if file != path && strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if sampleExtensions[strings.ToLower(filepath.Ext(file))] {
			add(file)
		}
		return nil
	})
	return out, err
}

// pickSamples takes n texts, one kind after another, so no single source
// fills the run.
func pickSamples(candidates []sampleText, n int, rng *rand.Rand) []sampleText {
	byKind := map[string][]sampleText{}
	seen := map[[32]byte]bool{}
	for _, c := range candidates {
		if sum := sha256.Sum256([]byte(c.text)); !seen[sum] {
			seen[sum] = true
			byKind[c.kind] = append(byKind[c.kind], c)
		}
	}
	kinds := make([]string, 0, len(byKind))
	for kind, texts := range byKind {
		kinds = append(kinds, kind)
		rng.Shuffle(len(texts), func(i, j int) { texts[i], texts[j] = texts[j], texts[i] })
	}
	slices.Sort(kinds)
	var out []sampleText
	for len(out) < n {
		took := false
		for _, kind := range kinds {
			if texts := byKind[kind]; len(texts) > 0 && len(out) < n {
				out = append(out, texts[0])
				byKind[kind] = texts[1:]
				took = true
			}
		}
		if !took {
			break
		}
	}
	return out
}

// kindSummary counts the real texts by where they came from.
func kindSummary(texts []sampleText) string {
	counts := map[string]int{}
	for _, t := range texts {
		if !t.synthetic {
			counts[strings.SplitN(t.kind, "/", 2)[0]]++
		}
	}
	parts := make([]string, 0, len(counts))
	for source, n := range counts {
		parts = append(parts, fmt.Sprintf("%s %d", source, n))
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}

// kindOf marks a text mostly in Chinese, Japanese or Korean, which the
// tokenizer splits nothing like the rest.
func kindOf(kind, text string) string {
	cjk, all := 0, 0
	for _, r := range text {
		all++
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
			cjk++
		}
	}
	if cjk*10 > all {
		return kind + "-cjk"
	}
	return kind
}

// window cuts a piece of minWindowBytes to maxSampleBytes out of a longer
// text, at line breaks where there are any and at character boundaries
// where there are none.
func window(text string, rng *rand.Rand) string {
	if len(text) <= maxSampleBytes {
		return text
	}
	size := minWindowBytes + rng.IntN(maxSampleBytes-minWindowBytes+1)
	start := rng.IntN(len(text) - size + 1)
	if i := strings.IndexByte(text[start:start+size], '\n'); i >= 0 && i < size/2 {
		start += i + 1
	}
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	end := min(len(text), start+size)
	if i := strings.LastIndexByte(text[start:end], '\n'); i > size/2 {
		end = start + i
	}
	for end > start && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[start:end]
}

// Material for the synthetic texts.
var (
	sampleWords = strings.Fields(`the of and to in is you that it for on are as with be this have from or one had by not but
		what all were when can there use an each which do how their if will up other about out many then them these so some
		would make like into time has look two more write go see number no way could people than first water been call who
		its now find long down day did get come made may part over new sound take only little work know place year live back
		give most very after thing our just name good sentence man think say great where help through much before line right
		too mean old any same tell follow came want show also around form three small set put end does another well large
		must big even such because turn here why ask went read need land different home move try kind hand picture again
		change off play air away animal house point page letter answer found study still learn should world function return
		error string config server request response value table index file user data system message token cache session
		account model stream event handler client update query buffer parse format result option default timeout`)
	sampleSentences = map[string][]string{
		"chinese": {"网关把每个请求转发到账号池中的一个账号。", "如果上游返回错误，客户端会收到对应协议的错误格式。", "配置文件保存后立即生效，不需要重启进程。",
			"请求日志默认只记录元数据，不保存对话内容。", "这个函数读取文件的前几行，然后解析出版本号。", "测试全部通过以后再提交代码。",
			"缓存命中率越高，单个请求的成本就越低。", "我们需要先确认用户的时区，再安排会议时间。", "数据库连接池的大小可以按并发量调整。",
			"错误信息会脱敏并截断，避免泄露账号信息。", "把日志级别调成调试模式，就能看到每一帧的内容。", "上线前请在测试环境完整跑一遍回归用例。"},
		"japanese": {"今日は良い天気ですね。", "私は東京に住んでいます。", "このプログラムはデータを読み込んで、結果をファイルに書き出します。",
			"エラーが発生した場合は、ログを確認してください。", "設定ファイルのパスを指定してから、サーバーを再起動します。",
			"テストはすべて成功しました。", "ありがとうございます。", "よろしくお願いします。"},
		"korean": {"안녕하세요.", "저는 서울에 살고 있습니다.", "이 프로그램은 데이터를 읽어서 결과를 파일에 씁니다.", "오류가 발생하면 로그를 확인하세요.",
			"설정 파일의 경로를 지정한 다음 서버를 다시 시작합니다.", "모든 테스트가 통과했습니다.", "감사합니다."},
		"russian": {"Привет!", "Я живу в Москве.", "Эта программа читает данные и записывает результат в файл.", "Если произошла ошибка, проверьте журнал.",
			"Укажите путь к файлу настроек и перезапустите сервер.", "Все тесты прошли успешно.", "Спасибо за помощь."},
		"accented": {"Bonjour à tous !", "Ce programme lit les données et écrit le résultat dans un fichier.", "Si une erreur se produit, vérifiez le journal.",
			"Größe, Straße, Übersicht, naïve, café, déjà vu.", "Señor, über, façade, coöperate, résumé, élève.", "¿Dónde está la estación? Está aquí."},
	}
	sampleEmoji   = strings.Fields("😀 😂 🥲 😍 🤔 😭 🎉 🔥 ✅ ❌ ⚠️ 👍 👎 🚀 💡 📌 📝 🐛 ✨ 🙏 💯 🤖 🧠 📦 🔧 🎯 ⭐ ❤️ 🙂 😅")
	sampleSymbols = strings.Fields("→ — … “quoted” ‘single’ • ✓ ✗ ° × ÷ ± ≤ ≥ ≠ ≈ ∞ © ® ™ € £ ¥ § ¶ † ‡ ← ↑ ↓ ⇒ ★ ☆ ■ □ ▲ ▼ ● ○")
)

// syntheticSamples are generated texts of the characters real texts rarely
// carry in bulk, so every feature has measurements to fit: digits, hashes,
// base64, emoji, other scripts, odd spacing and case.
func syntheticSamples(rng *rand.Rand) []sampleText {
	word := func() string { return sampleWords[rng.IntN(len(sampleWords))] }
	join := func(n int, sep string, part func() string) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = part()
		}
		return strings.Join(parts, sep)
	}
	digits := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte('0' + rng.IntN(10))
		}
		return string(b)
	}
	randomBytes := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.IntN(256))
		}
		return b
	}
	pick := func(chars string) string {
		i := rng.IntN(len(chars))
		return chars[i : i+1]
	}
	sentences := func(name string, n int, sep string) string {
		list := sampleSentences[name]
		return join(n, sep, func() string { return list[rng.IntN(len(list))] })
	}
	camel := func() string {
		w := word()
		for range 1 + rng.IntN(3) {
			next := word()
			w += strings.ToUpper(next[:1]) + next[1:]
		}
		return w
	}
	code := join(60, "\n", func() string {
		return strings.Repeat("\t", rng.IntN(3)) + camel() + " := " + word() + `("` + word() + `", ` + digits(1+rng.IntN(3)) + ")"
	})
	escaped, _ := json.Marshal(map[string]string{"command": code})
	chinese, _ := json.Marshal(map[string]string{"content": sentences("chinese", 30, "")})
	texts := map[string]string{
		"digits":      join(260, " ", func() string { return digits(1 + rng.IntN(12)) }),
		"long-digits": digits(1500),
		"hex": join(45, "\n", func() string {
			sum := sha256.Sum256(randomBytes(8))
			return hex.EncodeToString(sum[:])
		}),
		"base64": base64.StdEncoding.EncodeToString(randomBytes(1800)),
		"uuid": join(50, "\n", func() string {
			b := randomBytes(16)
			b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
			h := hex.EncodeToString(b)
			return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
		}),
		"indent": join(300, "\n", func() string {
			return strings.Repeat(" ", []int{0, 1, 2, 3, 4, 6, 8, 12, 16, 24}[rng.IntN(10)]) + word()
		}),
		"blank-lines": join(400, "", func() string { return word() + strings.Repeat("\n", 1+rng.IntN(4)) }),
		"tabs":        join(300, "\n", func() string { return strings.Repeat("\t", 1+rng.IntN(4)) + word() }),
		"punct": join(450, " ", func() string {
			return join(1+rng.IntN(4), "", func() string { return pick("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~") })
		}),
		"punct-dense": join(1600, "", func() string { return pick("(){}[];,.=+-*/<>!&|^%~?:\"'`#@$\\") }),
		"emoji":       join(500, " ", func() string { return sampleEmoji[rng.IntN(len(sampleEmoji))] }),
		"box-drawing": join(90, "\n", func() string {
			return strings.Repeat("│   ", rng.IntN(4)) + []string{"├── ", "└── "}[rng.IntN(2)] + word() + []string{".go", ".ts", ".md", "/", ".json"}[rng.IntN(5)]
		}),
		"symbols":    join(500, " ", func() string { return sampleSymbols[rng.IntN(len(sampleSymbols))] + " " + word() }),
		"chinese":    sentences("chinese", 60, ""),
		"japanese":   sentences("japanese", 60, ""),
		"korean":     sentences("korean", 60, " "),
		"russian":    sentences("russian", 60, " "),
		"accented":   sentences("accented", 60, " "),
		"words":      join(700, " ", word),
		"title-case": join(500, " ", func() string { w := word(); return strings.ToUpper(w[:1]) + w[1:] }),
		"all-caps":   join(400, " ", func() string { return strings.ToUpper(word()) }),
		"camel-case": join(260, " ", camel),
		"snake-case": join(260, " ", func() string { return join(2+rng.IntN(3), "_", word) }),
		"upper-ids":  join(250, " ", func() string { return strings.ToUpper(join(1+rng.IntN(3), "_", word)) }),
		"paths": join(70, "\n", func() string {
			path := join(2+rng.IntN(4), "/", word)
			return []string{"https://github.com/" + path + ".go", "/usr/local/" + path + ".py", `D:\Code\` + strings.ReplaceAll(path, "/", `\`) + ".ts", "./" + path + ".json"}[rng.IntN(4)]
		}),
		"code":            code,
		"json-escaped":    string(escaped),
		"unicode-escaped": asciiJSON(chinese),
	}
	names := make([]string, 0, len(texts))
	for name := range texts {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]sampleText, 0, len(names))
	for _, name := range names {
		out = append(out, sampleText{kind: "synthetic/" + name, source: "generated", text: texts[name], synthetic: true})
	}
	return out
}

// asciiJSON escapes every non-ASCII character of a JSON text as \uXXXX, the
// way JSON encoders with ensure_ascii write it.
func asciiJSON(data []byte) string {
	var b strings.Builder
	for _, r := range string(data) {
		switch {
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case r > 0xFFFF:
			r1, r2 := utf16Pair(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, r1, r2)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

func utf16Pair(r rune) (rune, rune) {
	r -= 0x10000
	return 0xD800 + (r>>10)&0x3FF, 0xDC00 + r&0x3FF
}
