package s3

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"net/http"
	"sort"
	"strings"
)

// aws-chunked 的三种载荷编码（x-amz-content-sha256 的取值）。
const (
	streamSigned          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"           // 每一片都带签名
	streamSignedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"  // 片不带签名，末尾一个总签名
	streamUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"          // 片不带签名，末尾只有校验和
)

const (
	maxChunkLine = 16 << 10 // 分片头那一行的最长字节数
	readBufSize  = 64 << 10
)

func isChunked(payload string) bool {
	switch payload {
	case streamSigned, streamSignedTrailer, streamUnsignedTrailer:
		return true
	}
	return false
}

// chunkSigner 记着逐片验签要用的材料。lastSig 是上一片（第一片则是请求本身）的签名。
type chunkSigner struct {
	key            []byte
	amzDate, scope string
	lastSig        string
	// perChunk：每一片都必须带签名。带尾部签名的编码里片本身是不签名的，
	// 全部内容到末尾才由那个总签名一次盖住。
	perChunk       bool
	wantTrailerSig bool
}

// chunkedReader 把 aws-chunked 的请求体还原成原始内容，边读边验签。
// 片的格式：<十六进制长度>[;chunk-signature=<sig>]\r\n<数据>\r\n，最后是长度为 0 的一片，
// 它后面可以跟若干尾部头行，再跟一个空行。
type chunkedReader struct {
	br        *bufio.Reader
	signer    *chunkSigner // nil：片里没有签名，也不要求尾部签名
	remaining int64        // 当前片还没读走的字节数
	inChunk   bool         // 正在读一片数据（remaining 为 0 但还没吃掉片尾的 \r\n 时也为真）
	done      bool
	err       error
	hash      hash.Hash // 当前片数据的 sha256
	partSig   string
	trailers  http.Header
	onTrailer func() // 尾部头解析完时回调，校验和靠它接上
}

func newChunkedReader(body io.Reader, sig *signature, secret, payload string) *chunkedReader {
	c := &chunkedReader{br: bufio.NewReaderSize(body, readBufSize), hash: sha256.New(), trailers: http.Header{}}
	if payload == streamSigned || payload == streamSignedTrailer {
		c.signer = &chunkSigner{
			key:            deriveKey(secret, sig.cred),
			amzDate:        sig.amzDate.Format(amzTimeFormat),
			scope:          sig.cred.scope(),
			lastSig:        strings.ToLower(sig.sig),
			perChunk:       payload == streamSigned,
			wantTrailerSig: payload == streamSignedTrailer,
		}
	}
	return c
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	for {
		if c.err != nil {
			return 0, c.err
		}
		if c.done {
			return 0, io.EOF
		}
		if c.remaining > 0 {
			if int64(len(p)) > c.remaining {
				p = p[:c.remaining]
			}
			n, err := c.br.Read(p)
			if n > 0 {
				c.remaining -= int64(n)
				c.hash.Write(p[:n])
				if c.remaining == 0 {
					if e := c.endChunk(); e != nil {
						return n, e
					}
				}
			}
			if err == io.EOF && c.remaining > 0 {
				err = errIncompleteBody
			}
			return n, err
		}
		if err := c.next(); err != nil {
			return 0, err
		}
	}
}

// endChunk 吃掉数据后面的 \r\n，再核对这一片的签名。
func (c *chunkedReader) endChunk() error {
	line, err := c.readLine()
	if err != nil {
		return err
	}
	if line != "" {
		return errBadChunk
	}
	c.inChunk = false
	if c.signer == nil || c.partSig == "" {
		return nil // 片里没有签名：要么本来就不签，要么留到尾部总签名去验
	}
	return c.verifyChunk()
}

func (c *chunkedReader) verifyChunk() error {
	sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + c.signer.amzDate + "\n" + c.signer.scope + "\n" + c.signer.lastSig +
		"\n" + emptySHA256 + "\n" + hex.EncodeToString(c.hash.Sum(nil))
	want := hex.EncodeToString(hmacSHA256(c.signer.key, []byte(sts)))
	got := strings.ToLower(c.partSig)
	if !hmac.Equal([]byte(want), []byte(got)) {
		return errSignatureMismatch
	}
	c.signer.lastSig = got
	return nil
}

// next 读下一片的头。
func (c *chunkedReader) next() error {
	line, err := c.readLine()
	if err != nil {
		return err
	}
	sizeText, ext, _ := strings.Cut(line, ";")
	sizeText = strings.TrimSpace(sizeText)
	n, err := parseUint(sizeText)
	if err != nil {
		return errBadChunk
	}
	c.partSig = ""
	ext = strings.TrimSpace(ext)
	if ext != "" {
		name, value, ok := strings.Cut(ext, "=")
		if !ok || strings.ToLower(strings.TrimSpace(name)) != "chunk-signature" {
			return errBadChunk
		}
		c.partSig = strings.TrimSpace(value)
	}
	if n == 0 {
		// 最后一片是空的，但它的签名同样盖住了「到这里就结束」这件事，不验的话
		// 中途截掉几片再补一个结尾是看不出来的。
		if c.signer != nil {
			if c.partSig == "" && c.signer.perChunk {
				return errBadChunk
			}
			if c.partSig != "" {
				c.hash.Reset()
				if err := c.verifyChunk(); err != nil {
					return err
				}
			}
		}
		return c.readTrailerChunk()
	}
	if c.signer != nil && c.signer.perChunk && c.partSig == "" {
		return errBadChunk
	}
	c.remaining = int64(n)
	c.inChunk = true
	c.hash.Reset()
	return nil
}

// readTrailerChunk 处理最后那一片：后面跟若干尾部头行，再跟一个空行。
func (c *chunkedReader) readTrailerChunk() error {
	for {
		line, err := c.readLine()
		if err != nil {
			return err
		}
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return errBadChunk
		}
		// 直接写进 map 而不用 Add：Add 会把键规范化成 X-Amz-Trailer-Signature 这样的写法，
		// 而总签名盖住的是小写名字，后面还得按小写去取值。
		name = strings.ToLower(strings.TrimSpace(name))
		c.trailers[name] = append(c.trailers[name], strings.TrimSpace(value))
	}
	if c.onTrailer != nil {
		c.onTrailer()
	}
	c.done = true
	if c.signer != nil && c.signer.wantTrailerSig {
		return c.verifyTrailer()
	}
	return nil
}

// verifyTrailer 核对尾部签名：对象是其余尾部头的规范串（小写名字排序，每个写成 name:value\n）。
func (c *chunkedReader) verifyTrailer() error {
	// 键是按小写存的，不能走 Header.Get：它会先把键规范化成 X-Amz-Trailer-Signature，反而找不到。
	var got string
	if vals := c.trailers["x-amz-trailer-signature"]; len(vals) > 0 {
		got = strings.ToLower(vals[0])
	}
	if got == "" {
		return errSignatureMismatch // 这种编码下尾部签名是必须带的
	}
	names := make([]string, 0, len(c.trailers))
	for name := range c.trailers {
		if name != "x-amz-trailer-signature" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(strings.Join(c.trailers[name], ","))
		b.WriteByte('\n')
	}
	sts := "AWS4-HMAC-SHA256-TRAILER\n" + c.signer.amzDate + "\n" + c.signer.scope + "\n" + c.signer.lastSig +
		"\n" + sha256Hex(b.String())
	want := hex.EncodeToString(hmacSHA256(c.signer.key, []byte(sts)))
	if !hmac.Equal([]byte(want), []byte(got)) {
		return errSignatureMismatch
	}
	c.signer.lastSig = got
	return nil
}

// readLine 读一行，去掉行尾的 \r\n 或 \n。行太长或读了一半就断掉都算坏请求。
func (c *chunkedReader) readLine() (string, error) {
	var b strings.Builder
	for b.Len() <= maxChunkLine {
		by, err := c.br.ReadByte()
		if err != nil {
			return "", errIncompleteBody
		}
		if by == '\n' {
			return strings.TrimSuffix(b.String(), "\r"), nil
		}
		b.WriteByte(by)
	}
	return "", errBadChunk
}

// parseUint 解析分片头里的十六进制长度，大小写都认。
func parseUint(s string) (uint64, error) {
	if s == "" {
		return 0, errBadChunk
	}
	var n uint64
	for i := 0; i < len(s); i++ {
		d := s[i]
		switch {
		case d >= '0' && d <= '9':
			d -= '0'
		case d >= 'a' && d <= 'f':
			d -= 'a' - 10
		case d >= 'A' && d <= 'F':
			d -= 'A' - 10
		default:
			return 0, errBadChunk
		}
		n = n<<4 | uint64(d)
		if n > 1<<40 {
			return 0, errBadChunk
		}
	}
	return n, nil
}
