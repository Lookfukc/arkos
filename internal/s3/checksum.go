package s3

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"sort"
	"strings"
)

var crc64NVMETable = crc64.MakeTable(0xad93d23594c93659)

// S3 认可的五种校验和。name 用在 x-amz-checksum-<name> 头里，display 用在错误信息里。
var checksumAlgos = []struct {
	name, display string
	newHash       func() hash.Hash
}{
	{"crc32", "CRC32", func() hash.Hash { return crc32.NewIEEE() }},
	{"crc32c", "CRC32C", func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) }},
	{"crc64nvme", "CRC64NVME", func() hash.Hash { return crc64.New(crc64NVMETable) }},
	{"sha1", "SHA1", sha1.New},
	{"sha256", "SHA256", sha256.New},
}

type checksums struct {
	want     map[string]string    // 算法 → 请求给的值（base64）
	hashes   map[string]hash.Hash // 读请求体时顺手算
	trailers []string             // 约定放在尾部头里的算法名
}

// parseChecksums 收集请求上的校验和要求：头里的 x-amz-checksum-<算法>，以及 x-amz-trailer 里约定的尾部头。
func parseChecksums(r *http.Request) *checksums {
	cs := &checksums{want: map[string]string{}, hashes: map[string]hash.Hash{}}
	for _, a := range checksumAlgos {
		if v := strings.TrimSpace(r.Header.Get("x-amz-checksum-" + a.name)); v != "" {
			cs.add(a.name, v)
		}
	}
	for _, name := range strings.Split(r.Header.Get("x-amz-trailer"), ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if algo, ok := strings.CutPrefix(name, "x-amz-checksum-"); ok && validAlgo(algo) {
			cs.trailers = append(cs.trailers, algo)
			cs.ensureHash(algo)
		}
	}
	if len(cs.want) == 0 && len(cs.trailers) == 0 {
		return nil
	}
	return cs
}

func validAlgo(algo string) bool {
	for _, a := range checksumAlgos {
		if a.name == algo {
			return true
		}
	}
	return false
}

func (cs *checksums) ensureHash(algo string) {
	if _, ok := cs.hashes[algo]; ok {
		return
	}
	for _, a := range checksumAlgos {
		if a.name == algo {
			cs.hashes[algo] = a.newHash()
			return
		}
	}
}

// add 记下一个算法的期望值并建好对应的哈希。值形如 "base64" 或 "base64:1"，后面的 ":1" 只是「算法已确定」的标记。
func (cs *checksums) add(algo, value string) {
	if !validAlgo(algo) {
		return
	}
	value, _, _ = strings.Cut(strings.TrimSpace(value), ":")
	cs.want[algo] = value
	cs.ensureHash(algo)
}

// wrap 让请求体在读的过程中顺带把各个哈希算出来。
func (cs *checksums) wrap(r io.Reader) io.Reader {
	ws := make([]io.Writer, 0, len(cs.hashes))
	for _, h := range cs.hashes {
		ws = append(ws, h)
	}
	return io.TeeReader(r, io.MultiWriter(ws...))
}

// trailer 在尾部头解析完后调用：把约定的校验和收进来。
func (cs *checksums) trailer(h http.Header) {
	for name, values := range h {
		if algo, ok := strings.CutPrefix(strings.ToLower(name), "x-amz-checksum-"); ok && len(values) > 0 {
			cs.add(algo, values[len(values)-1])
		}
	}
}

// verify 核对所有校验和。约定的尾部头没出现也算失败。
func (cs *checksums) verify() error {
	for _, algo := range cs.trailers {
		if _, ok := cs.want[algo]; !ok {
			return errMissingTrailer
		}
	}
	names := make([]string, 0, len(cs.want))
	for name := range cs.want {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, algo := range names {
		given, err := base64.StdEncoding.DecodeString(cs.want[algo])
		if err != nil || len(given) == 0 {
			return invalidArgument("The " + cs.display(algo) + " you specified is not valid.")
		}
		sum := cs.hashes[algo].Sum(nil)
		if string(sum) != string(given) {
			return badDigest(cs.display(algo))
		}
	}
	return nil
}

func (cs *checksums) display(algo string) string {
	for _, a := range checksumAlgos {
		if a.name == algo {
			return a.display
		}
	}
	return strings.ToUpper(algo)
}
