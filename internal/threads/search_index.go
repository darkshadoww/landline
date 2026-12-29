package threads

import (
	"bufio"
	"bytes"
	"encoding/json"
	"hash/fnv"
	"io"
	"os"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/delty/landline/internal/store"
)

const (
	maxIndexFiles       = 512
	maxIndexTotalBytes  = 128 << 20
	maxFieldBytes       = 2 << 20
	maxToolFieldBytes   = 1 << 20
	fieldHeadKeepBytes  = 256 << 10
	coldCapBytes        = 64 << 20
	coldHeadBytes       = 512 << 10
	coldTailBytes       = 32 << 20
	maxIndexedLineBytes = 512 << 10
	maxChunkChars       = 32768
	maxToolChunkChars   = 16384
	maxSeenLineHashes   = 20000
)

type fieldMask uint8

const (
	fieldTitle fieldMask = 1 << iota
	fieldUser
	fieldSystem
	fieldAssistant
	fieldTool
)

type transcriptMeta struct {
	cwd       string
	title     string
	preview   string
	firstUser string
}

type cachedDoc struct {
	key          string
	size         int64
	mtimeNano    int64
	lastAccess   int64
	cachedBytes  int64
	seenLines    map[uint64]struct{}
	userB        strings.Builder
	sysB         strings.Builder
	asstB        strings.Builder
	toolB        strings.Builder
	user         string
	sys          string
	asst         string
	tool         string
	meta         transcriptMeta
	tailLoaded   bool
	lastAt       string
	lastUnix     int64
	lastSnippet  string
	turnCount    int
}

type docSnapshot struct {
	user string
	sys  string
	asst string
	tool string
	meta transcriptMeta
}

var (
	indexMu         sync.Mutex
	indexCache      = map[string]*cachedDoc{}
	indexTick       int64
	indexTotalBytes int64
)

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func isSpecificTerm(raw string) bool {
	if len(raw) >= 7 {
		return true
	}
	for _, r := range raw {
		if (r >= '0' && r <= '9') || r == '@' || r == '.' || r == '_' || r == '-' || r == '/' || r == ':' {
			return true
		}
	}
	return false
}

func countTermHits(low, term string, wordBoundary bool, capHits int) int {
	if low == "" || term == "" || capHits <= 0 {
		return 0
	}
	hits := 0
	idx := 0
	for hits < capHits {
		pos := strings.Index(low[idx:], term)
		if pos < 0 {
			break
		}
		start := idx + pos
		end := start + len(term)
		ok := true
		if wordBoundary {
			if start > 0 {
				r, _ := utf8.DecodeLastRuneInString(low[:start])
				if isWordRune(r) {
					ok = false
				}
			}
			if ok && end < len(low) {
				r, _ := utf8.DecodeRuneInString(low[end:])
				if isWordRune(r) {
					ok = false
				}
			}
		}
		if ok {
			hits++
		}
		idx = start + len(term)
		if idx >= len(low) {
			break
		}
	}
	return hits
}

func lineHash64(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func trimUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func compactField(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	headKeep := fieldHeadKeepBytes
	if headKeep > maxBytes/4 {
		headKeep = maxBytes / 4
	}
	head := trimUTF8(s, headKeep)
	if nl := strings.LastIndexByte(head, '\n'); nl > 0 {
		head = head[:nl]
	}
	tailBudget := maxBytes - len(head) - 1
	if tailBudget <= 0 {
		return head
	}
	start := len(s) - tailBudget
	if start < 0 {
		start = 0
	}
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	tail := s[start:]
	if nl := strings.IndexByte(tail, '\n'); nl >= 0 && nl+1 < len(tail) {
		tail = tail[nl+1:]
	}
	return head + "\n" + tail
}

func discardLine(r *bufio.Reader) {
	for {
		_, err := r.ReadSlice('\n')
		if err != bufio.ErrBufferFull {
			return
		}
	}
}

func (d *cachedDoc) appendText(b *strings.Builder, raw string, maxLen int) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	raw = trimUTF8(raw, maxLen)
	low := strings.ToLower(raw)
	if d.seenLines == nil {
		d.seenLines = map[uint64]struct{}{}
	}
	for _, ln := range strings.Split(low, "\n") {
		ln = strings.TrimSpace(ln)
		if len(ln) < 2 {
			continue
		}
		// Skip base64 or packed binary lines (long single tokens without spaces).
		if len(ln) > 256 && !strings.ContainsRune(ln[:256], ' ') {
			continue
		}
		h := lineHash64(ln)
		if _, ok := d.seenLines[h]; ok {
			continue
		}
		if len(d.seenLines) < maxSeenLineHashes {
			d.seenLines[h] = struct{}{}
		}
		b.WriteString(ln)
		b.WriteByte('\n')
	}
}

func (d *cachedDoc) reset() {
	d.size = 0
	d.mtimeNano = 0
	d.seenLines = nil
	d.userB.Reset()
	d.sysB.Reset()
	d.asstB.Reset()
	d.toolB.Reset()
	d.user, d.sys, d.asst, d.tool = "", "", "", ""
	d.meta = transcriptMeta{}
	d.tailLoaded = false
	d.lastAt, d.lastUnix, d.lastSnippet, d.turnCount = "", 0, "", 0
}

func (d *cachedDoc) finalizeStrings() {
	d.user = compactField(d.userB.String(), maxFieldBytes)
	d.sys = compactField(d.sysB.String(), maxFieldBytes)
	d.asst = compactField(d.asstB.String(), maxFieldBytes)
	d.tool = compactField(d.toolB.String(), maxToolFieldBytes)
	d.userB.Reset()
	d.sysB.Reset()
	d.asstB.Reset()
	d.toolB.Reset()
	d.cachedBytes = int64(len(d.user) + len(d.sys) + len(d.asst) + len(d.tool) + len(d.seenLines)*24)
}

func scanReaderLines(r *bufio.Reader, fn func(line []byte)) {
	var overflow bytes.Buffer
	for {
		frag, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			if overflow.Len() <= maxIndexedLineBytes {
				overflow.Write(frag)
			}
			continue
		}
		if overflow.Len() > 0 {
			if overflow.Len() <= maxIndexedLineBytes {
				overflow.Write(frag)
				fn(overflow.Bytes())
			}
			overflow.Reset()
		} else if len(frag) > 0 && len(frag) <= maxIndexedLineBytes {
			fn(frag)
		}
		if err != nil {
			break
		}
	}
}

func indexTranscriptLine(line []byte, kind string, doc *cachedDoc) {
	switch kind {
	case "agy":
		if !bytes.Contains(line, []byte(`"USER_INPUT"`)) &&
			!bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) &&
			!bytes.Contains(line, []byte(`"SYSTEM_MESSAGE"`)) {
			return
		}
		var rec struct {
			Type      string          `json:"type"`
			Content   string          `json:"content"`
			Response  string          `json:"response"`
			ToolCalls json.RawMessage `json:"tool_calls"`
		}
		if json.Unmarshal(line, &rec) != nil {
			return
		}
		switch rec.Type {
		case "USER_INPUT":
			txt := cleanAgyText(rec.Content)
			if txt != "" && doc.meta.firstUser == "" {
				doc.meta.firstUser = store.Clip(strings.Join(strings.Fields(txt), " "), 120)
			}
			doc.appendText(&doc.userB, txt, maxChunkChars)
		case "SYSTEM_MESSAGE":
			doc.appendText(&doc.sysB, rec.Content, maxChunkChars)
		case "PLANNER_RESPONSE":
			txt := rec.Response
			if txt == "" {
				txt = rec.Content
			}
			doc.appendText(&doc.asstB, txt, maxChunkChars)
			if len(rec.ToolCalls) > 0 {
				doc.appendText(&doc.toolB, string(rec.ToolCalls), maxToolChunkChars)
			}
		}

	case "codex":
		if (!bytes.Contains(line, []byte(`"response_item"`)) && !bytes.Contains(line, []byte(`"event_msg"`))) ||
			bytes.Contains(line, []byte(`"type":"reasoning"`)) ||
			bytes.Contains(line, []byte(`"type": "reasoning"`)) {
			return
		}
		var rec struct {
			Type    string `json:"type"`
			Payload struct {
				Type      string `json:"type"`
				Role      string `json:"role"`
				Message   string `json:"message"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
				Input     string `json:"input"`
				Content   []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &rec) != nil {
			return
		}
		switch rec.Type {
		case "response_item":
			switch rec.Payload.Type {
			case "reasoning":
				return
			case "function_call", "custom_tool_call":
				doc.appendText(&doc.toolB, rec.Payload.Name+" "+rec.Payload.Arguments+" "+rec.Payload.Input, maxToolChunkChars)
			default:
				var parts []string
				for _, c := range rec.Payload.Content {
					if c.Text != "" {
						parts = append(parts, c.Text)
					}
				}
				txt := strings.Join(parts, "\n")
				if rec.Payload.Role == "user" {
					doc.appendText(&doc.userB, txt, maxChunkChars)
				} else if rec.Payload.Role == "assistant" {
					doc.appendText(&doc.asstB, txt, maxChunkChars)
				}
			}
		case "event_msg":
			switch rec.Payload.Type {
			case "user_message":
				doc.appendText(&doc.userB, rec.Payload.Message, maxChunkChars)
			case "agent_message":
				doc.appendText(&doc.asstB, rec.Payload.Message, maxChunkChars)
			}
		}

	case "claude":
		isTurn := bytes.Contains(line, []byte(`"type":"user"`)) ||
			bytes.Contains(line, []byte(`"type":"assistant"`)) ||
			bytes.Contains(line, []byte(`"type": "user"`)) ||
			bytes.Contains(line, []byte(`"type": "assistant"`))
		isMeta := bytes.Contains(line, []byte(`"customTitle"`)) ||
			bytes.Contains(line, []byte(`"aiTitle"`)) ||
			bytes.Contains(line, []byte(`"lastPrompt"`))
		if !isTurn && !isMeta {
			return
		}
		var rec struct {
			Type        string `json:"type"`
			IsMeta      bool   `json:"isMeta"`
			IsSidechain bool   `json:"isSidechain"`
			CWD         string `json:"cwd"`
			AITitle     string `json:"aiTitle"`
			CustomTitle string `json:"customTitle"`
			LastPrompt  string `json:"lastPrompt"`
			Message     struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil {
			return
		}
		if rec.CWD != "" {
			doc.meta.cwd = rec.CWD
		}
		if rec.CustomTitle != "" {
			doc.meta.title = rec.CustomTitle
		} else if rec.AITitle != "" && doc.meta.title == "" {
			doc.meta.title = rec.AITitle
		}
		if rec.LastPrompt != "" {
			doc.meta.preview = rec.LastPrompt
		}
		if rec.IsMeta || rec.IsSidechain {
			return
		}
		if rec.Type == "user" || rec.Type == "assistant" {
			txt := extractClaudeText(rec.Message.Content)
			if txt != "" {
				if rec.Type == "user" && doc.meta.firstUser == "" {
					doc.meta.firstUser = txt
				}
				if rec.Type == "user" {
					doc.appendText(&doc.userB, txt, maxChunkChars)
				} else {
					doc.appendText(&doc.asstB, txt, maxChunkChars)
				}
			}
			var blocks []struct {
				Type  string          `json:"type"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			}
			if json.Unmarshal(rec.Message.Content, &blocks) == nil {
				for _, b := range blocks {
					if b.Type == "tool_use" {
						doc.appendText(&doc.toolB, b.Name+" "+string(b.Input), maxToolChunkChars)
					}
				}
			}
		}
	}
}

func evictCacheLocked(maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = maxIndexTotalBytes
	}
	for len(indexCache) > maxIndexFiles || (len(indexCache) > 1 && indexTotalBytes > maxBytes) {
		var oldestKey string
		var oldestTick int64
		for k, v := range indexCache {
			if oldestKey == "" || v.lastAccess < oldestTick {
				oldestKey = k
				oldestTick = v.lastAccess
			}
		}
		if oldestKey == "" {
			return
		}
		indexTotalBytes -= indexCache[oldestKey].cachedBytes
		if indexTotalBytes < 0 {
			indexTotalBytes = 0
		}
		delete(indexCache, oldestKey)
	}
}

func getOrUpdateDoc(home, path, kind string) (docSnapshot, bool) {
	if path == "" {
		return docSnapshot{}, false
	}
	st, err := os.Stat(path)
	if err != nil {
		return docSnapshot{}, false
	}
	size := st.Size()
	mtime := st.ModTime().UnixNano()
	key := home + "\x00" + path

	indexMu.Lock()
	doc, ok := indexCache[key]
	if ok && doc.size == size && doc.mtimeNano == mtime {
		indexTick++
		doc.lastAccess = indexTick
		snap := docSnapshot{user: doc.user, sys: doc.sys, asst: doc.asst, tool: doc.tool, meta: doc.meta}
		indexMu.Unlock()
		return snap, true
	}
	// Clone current working state outside lock while performing file I/O, or create fresh.
	work := &cachedDoc{key: key}
	if ok && size > doc.size {
		// Copy incremental state safely only if unchanged by another worker; to keep file I/O simple and race-free,
		// detach pointer on update or update under per-doc sequence. Copying accumulated builders is only done for the few changed files.
		work.size = doc.size
		work.seenLines = make(map[uint64]struct{}, len(doc.seenLines))
		for k, v := range doc.seenLines {
			work.seenLines[k] = v
		}
		work.userB.WriteString(doc.user)
		work.sysB.WriteString(doc.sys)
		work.asstB.WriteString(doc.asst)
		work.toolB.WriteString(doc.tool)
		work.meta = doc.meta
	}
	indexMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return docSnapshot{}, false
	}
	defer f.Close()
	st2, err := f.Stat()
	if err != nil {
		return docSnapshot{}, false
	}
	curSize := st2.Size()
	curMtime := st2.ModTime().UnixNano()
	if curSize < work.size {
		work.reset()
	}

	if work.size == 0 && curSize > coldCapBytes {
		head := make([]byte, coldHeadBytes)
		n, _ := io.ReadFull(f, head)
		if n > 0 {
			scanReaderLines(bufio.NewReaderSize(bytes.NewReader(head[:n]), 64<<10), func(line []byte) {
				indexTranscriptLine(line, kind, work)
			})
		}
		if _, err := f.Seek(curSize-coldTailBytes, io.SeekStart); err == nil {
			r := bufio.NewReaderSize(f, 256<<10)
			discardLine(r)
			scanReaderLines(r, func(line []byte) {
				indexTranscriptLine(line, kind, work)
			})
		}
	} else {
		if work.size > 0 {
			if _, err := f.Seek(work.size, io.SeekStart); err != nil {
				work.reset()
				_, _ = f.Seek(0, io.SeekStart)
			}
		}
		r := bufio.NewReaderSize(f, 128<<10)
		scanReaderLines(r, func(line []byte) {
			indexTranscriptLine(line, kind, work)
		})
	}
	work.size = curSize
	work.mtimeNano = curMtime
	work.finalizeStrings()

	indexMu.Lock()
	indexTick++
	work.lastAccess = indexTick
	// Keep latest if two goroutines raced cleanly; same size wins.
	if cur, exists := indexCache[key]; !exists || work.size >= cur.size {
		if exists {
			indexTotalBytes -= cur.cachedBytes
		}
		indexCache[key] = work
		indexTotalBytes += work.cachedBytes
		evictCacheLocked(maxIndexTotalBytes)
	}
	snap := docSnapshot{user: work.user, sys: work.sys, asst: work.asst, tool: work.tool, meta: work.meta}
	indexMu.Unlock()
	return snap, true
}

func getCachedTailSummary(home, path, kind string) (lastAt string, lastUnix int64, snippet string, turnCount int, claudeMeta transcriptMeta, ok bool) {
	if path == "" {
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		return
	}
	key := home + "\x00" + path
	size := st.Size()
	mtime := st.ModTime().UnixNano()

	indexMu.Lock()
	doc, exists := indexCache[key]
	if exists && doc.tailLoaded && doc.size == size && doc.mtimeNano == mtime {
		lastAt, lastUnix, snippet, turnCount, claudeMeta, ok = doc.lastAt, doc.lastUnix, doc.lastSnippet, doc.turnCount, doc.meta, true
		indexMu.Unlock()
		return
	}
	indexMu.Unlock()

	var turns []Turn
	switch kind {
	case "agy":
		turns = parseAgyTranscriptAll(path, 96<<10, 512<<10)
	case "codex":
		turns, _ = parseCodexRollout(path, 96<<10, 512<<10)
	case "claude":
		claudeMeta.cwd, claudeMeta.title, claudeMeta.preview, turns = inspectClaudeSession(path, 96<<10, 512<<10)
	}
	lastAt, lastUnix, snippet = summarizeTurns(turns)
	turnCount = len(turns)

	indexMu.Lock()
	if cur, ex := indexCache[key]; ex && cur.size == size && cur.mtimeNano == mtime {
		cur.lastAt = lastAt
		cur.lastUnix = lastUnix
		cur.lastSnippet = snippet
		cur.turnCount = turnCount
		cur.tailLoaded = true
	}
	indexMu.Unlock()
	return lastAt, lastUnix, snippet, turnCount, claudeMeta, true
}

type evalResult struct {
	matchedTerms []string
	matchedIn    []string
	matchSource  string
	matchHits    int
	matchScore   int
}

func evalTerms(metaHay string, doc docSnapshot, terms []queryTerm) evalResult {
	if len(terms) == 0 {
		return evalResult{matchSource: "recent"}
	}
	lowMeta := strings.ToLower(metaHay)
	var matched []string
	var inMask fieldMask
	totalHits := 0
	score := 0

	for _, qt := range terms {
		termHits := 0
		termScore := 0
		mult := 1
		if qt.specific {
			mult = 2
		}
		if mh := countTermHits(lowMeta, qt.raw, qt.wordBoundary, 5); mh > 0 {
			inMask |= fieldTitle
			termHits += mh
			termScore += 100*mult + mh*5*mult
		}
		if uh := countTermHits(doc.user, qt.raw, qt.wordBoundary, 20); uh > 0 {
			inMask |= fieldUser
			termHits += uh
			termScore += 30*mult + uh*2*mult
		}
		if sh := countTermHits(doc.sys, qt.raw, qt.wordBoundary, 20); sh > 0 {
			inMask |= fieldSystem
			termHits += sh
			termScore += 25*mult + sh*2*mult
		}
		if ah := countTermHits(doc.asst, qt.raw, qt.wordBoundary, 20); ah > 0 {
			inMask |= fieldAssistant
			termHits += ah
			termScore += 15*mult + ah*2*mult
		}
		if th := countTermHits(doc.tool, qt.raw, qt.wordBoundary, 20); th > 0 {
			inMask |= fieldTool
			termHits += th
			termScore += 10*mult + th*1*mult
		}
		if termHits > 0 {
			matched = append(matched, qt.raw)
			totalHits += termHits
			score += termScore
		}
	}
	if len(matched) == 0 {
		return evalResult{}
	}
	matchedIn := make([]string, 0, 5)
	if inMask&fieldTitle != 0 {
		matchedIn = append(matchedIn, "title")
	}
	if inMask&fieldUser != 0 {
		matchedIn = append(matchedIn, "user")
	}
	if inMask&fieldSystem != 0 {
		matchedIn = append(matchedIn, "system")
	}
	if inMask&fieldAssistant != 0 {
		matchedIn = append(matchedIn, "assistant")
	}
	if inMask&fieldTool != 0 {
		matchedIn = append(matchedIn, "tool")
	}
	score += len(matchedIn) * 5
	src := "transcript"
	if inMask&fieldTitle != 0 {
		src = "title"
	}
	return evalResult{
		matchedTerms: matched,
		matchedIn:    matchedIn,
		matchSource:  src,
		matchHits:    totalHits,
		matchScore:   score,
	}
}

func runWorkerPool[T any](items []T, workers int, fn func(item T)) {
	if len(items) == 0 {
		return
	}
	if workers <= 0 || len(items) < workers {
		workers = len(items)
	}
	if workers > 4 {
		workers = 4
	}
	ch := make(chan T, len(items))
	for _, it := range items {
		ch <- it
	}
	close(ch)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range ch {
				fn(it)
			}
		}()
	}
	wg.Wait()
}
