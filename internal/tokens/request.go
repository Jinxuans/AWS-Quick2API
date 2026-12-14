package tokens

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash"
	"image"
	_ "image/gif" // image.DecodeConfig reads the sizes of the picture types a client sends
	_ "image/jpeg"
	_ "image/png"
	"math"
	"time"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"quick2api/internal/chat"
)

// Anthropic's published rule for what an image costs: width × height / 750
// tokens, after an image with a side longer than maxImageEdge pixels is
// scaled down to it, and never more than maxImageTokens (a larger image is
// scaled down to that size too).
const (
	maxImageEdge   = 1568
	maxImageTokens = 1600
)

// Count is the tokens of a request by part.
type Count struct {
	System   int `json:"system"`
	Tools    int `json:"tools"`
	Messages int `json:"messages"`
	Images   int `json:"images"`
	total    int
}

// Total is the request's tokens: the parts' sum, rounded once.
func (c Count) Total() int { return c.total }

// Request counts what the client sent: the system prompt, each tool's name,
// description and schema, and every message's text, tool calls (name and
// arguments) and tool results, and the reasoning an assistant turn came back
// with (chat.Message.Thinking), which Anthropic keeps in the prompt. An image
// costs what its size costs; one whose size is unknown (a URL, history that
// kept only its digest), and any document, costs the most an image can. The
// gateway's own text is not counted: Quick's prompt and the per-turn
// directives.
func (m *Counter) Request(req chat.Request) Count {
	var tools, system, text, images float64
	m.walk(req, nil, func(b block) {
		switch b.part {
		case partTools:
			tools += b.text
		case partSystem:
			system += b.text
		default:
			text += b.text
		}
		images += b.images
	})
	return Count{System: round(system), Tools: round(tools), Messages: round(text), Images: round(images),
		total: round(tools + system + text + images)}
}

// Prompt is a request's prompt block by block, as a prompt cache reads it.
type Prompt struct {
	blocks []promptBlock
}

type promptBlock struct {
	end    float64       // tokens of every block up to and including this one
	prefix [2]uint64     // names the prompt up to and including this block
	ttl    time.Duration // the block's breakpoint: how long a write lasts, 0 for none
}

// Prompt counts req block by block in the order the model reads it, each
// block naming the prefix it ends (see Cache).
func (m *Counter) Prompt(req chat.Request) Prompt {
	n := len(req.Tools) + 1
	for _, message := range req.Messages {
		n += len(message.Blocks) + 1
	}
	p := Prompt{blocks: make([]promptBlock, 0, n)}
	total := 0.0
	m.walk(req, newPrefixHash(), func(b block) {
		total += b.text + b.images
		p.blocks = append(p.blocks, promptBlock{end: total, prefix: b.prefix, ttl: breakpointTTL(b.cache)})
	})
	return p
}

// Tokens is the prompt's size, as Request counts it in total.
func (p Prompt) Tokens() int {
	if len(p.blocks) == 0 {
		return 0
	}
	return round(p.blocks[len(p.blocks)-1].end)
}

func breakpointTTL(cache string) time.Duration {
	switch cache {
	case "":
		return 0
	case "1h":
		return time.Hour
	}
	return 5 * time.Minute
}

// part is which part of a request a block belongs to.
type part uint8

const (
	partTools part = iota
	partSystem
	partMessages
)

// block is one billable block of a request: what it costs and, when the
// walk hashes, the prefix it ends.
type block struct {
	part         part
	text, images float64
	cache        string // its breakpoint (chat.Block.Cache)
	prefix       [2]uint64
}

// walk visits the billable blocks of req in the order the model reads them:
// each tool, the system prompt, then every message: its thinking, as one
// block, and each of its blocks. With a prefixHash it names each block's
// prefix too.
func (m *Counter) walk(req chat.Request, hash *prefixHash, visit func(block)) {
	for _, tool := range req.Tools {
		schema := compactJSON(tool.Schema)
		b := block{part: partTools, cache: tool.Cache, text: m.estimate(tool.Name) + m.estimate(tool.Description) + m.estimate(schema)}
		if hash != nil {
			hash.begin('T')
			hash.field(tool.Name)
			hash.field(tool.Description)
			hash.field(schema)
			b.prefix = hash.end()
		}
		visit(b)
	}
	if req.System != "" {
		b := block{part: partSystem, cache: req.SystemCache, text: m.estimate(req.System)}
		if hash != nil {
			hash.begin('S')
			hash.field(req.System)
			b.prefix = hash.end()
		}
		visit(b)
	}
	attached := attachments{req: &req}
	for _, message := range req.Messages {
		if message.Thinking != "" {
			b := block{part: partMessages, text: m.estimate(message.Thinking)}
			if hash != nil {
				hash.begin('R')
				hash.field(message.Thinking)
				b.prefix = hash.end()
			}
			visit(b)
		}
		for _, mb := range message.Blocks {
			b := block{part: partMessages, cache: mb.Cache}
			if hash != nil {
				hash.begin('M')
				hash.field(message.Role)
				hash.field(mb.Type)
			}
			switch mb.Type {
			case "text":
				b.text = m.estimate(mb.Text)
				if hash != nil {
					hash.field(mb.Text)
				}
			case "tool_use":
				input := compactJSON(mb.Input)
				b.text = m.estimate(mb.Name) + m.estimate(input)
				if hash != nil {
					hash.field(chat.ToolID(mb.ID))
					hash.field(mb.Name)
					hash.field(input)
				}
			case "tool_result":
				if hash != nil {
					hash.field(chat.ToolID(mb.ToolUseID))
					hash.flag(mb.IsError)
				}
				for _, content := range mb.Content {
					switch content.Type {
					case "text":
						b.text += m.estimate(content.Text)
						if hash != nil {
							hash.field(content.Text)
						}
					case "image":
						b.images += float64(imageCost(attached.of(content)))
						if hash != nil {
							hash.field(content.Digest)
						}
					}
				}
			case "image":
				b.images = float64(imageCost(attached.of(mb)))
				if hash != nil {
					hash.field(mb.Digest)
				}
			default:
				continue
			}
			if hash != nil {
				b.prefix = hash.end()
			}
			visit(b)
		}
	}
}

// attachments finds an image block's bytes: on the block (a tool result's
// image) or among the request's own attachments, by digest.
type attachments struct {
	req      *chat.Request
	byDigest map[string]*chat.Image
}

func (a *attachments) of(b chat.Block) *chat.Image {
	if b.Image != nil {
		return b.Image
	}
	if a.byDigest == nil {
		a.byDigest = make(map[string]*chat.Image, len(a.req.Images))
		for i := range a.req.Images {
			a.byDigest[chat.ImageDigest(a.req.Images[i])] = &a.req.Images[i]
		}
	}
	return a.byDigest[b.Digest]
}

// imageCost is what one image or document costs.
func imageCost(img *chat.Image) int {
	if img == nil || img.File || len(img.Data) == 0 {
		return maxImageTokens
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(img.Data))
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return maxImageTokens
	}
	return imageTokens(config.Width, config.Height)
}

// imageTokens is what a picture of width × height pixels costs.
func imageTokens(width, height int) int {
	w, h := float64(width), float64(height)
	if long := max(w, h); long > maxImageEdge {
		w, h = w*maxImageEdge/long, h*maxImageEdge/long
	}
	return int(min(math.Ceil(w*h/750), maxImageTokens))
}

func round(tokens float64) int { return int(math.Round(tokens)) }

// compactJSON renders a JSON value without the whitespace the client
// happened to send, so formatting does not change the count.
func compactJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, raw); err != nil {
		return string(raw)
	}
	return buffer.String()
}

// prefixHash names the prefixes of a prompt: each block's name covers the
// name of every block before it, so two prompts name a prefix alike exactly
// as far as they agree. A name is SHA-256 cut to 128 bits: no client can
// make two prompts collide, and every process names a prompt alike, so the
// cache they key survives a restart (Cache.Save).
type prefixHash struct {
	h      hash.Hash
	sum    [2]uint64
	digest [sha256.Size]byte
	// buf carries what is hashed: SHA-256 takes no string, and converting
	// each field would copy the whole prompt once more.
	buf [4096]byte
}

func newPrefixHash() *prefixHash { return &prefixHash{h: sha256.New()} }

// begin starts the next block, of kind, on top of the prefix so far.
func (h *prefixHash) begin(kind byte) {
	h.h.Reset()
	binary.LittleEndian.PutUint64(h.buf[:8], h.sum[0])
	binary.LittleEndian.PutUint64(h.buf[8:16], h.sum[1])
	h.buf[16] = kind
	h.h.Write(h.buf[:17])
}

// field adds one field of the block, its length first, so that fields
// cannot run into each other.
func (h *prefixHash) field(s string) {
	binary.LittleEndian.PutUint64(h.buf[:8], uint64(len(s)))
	n := copy(h.buf[8:], s)
	h.h.Write(h.buf[:8+n])
	for s = s[n:]; s != ""; s = s[n:] {
		n = copy(h.buf[:], s)
		h.h.Write(h.buf[:n])
	}
}

func (h *prefixHash) flag(on bool) {
	if on {
		h.field("1")
		return
	}
	h.field("0")
}

// end finishes the block and returns the name of the prefix it ends.
func (h *prefixHash) end() [2]uint64 {
	sum := h.h.Sum(h.digest[:0])
	h.sum = [2]uint64{binary.LittleEndian.Uint64(sum[:8]), binary.LittleEndian.Uint64(sum[8:16])}
	return h.sum
}
