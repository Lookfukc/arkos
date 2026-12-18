package volume

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// loneRecord 装出一条记录（记录头 + 数据），当成一次推送给副本的请求体：sizes 是这个卷里前面各条数据的长度，
// 所以它前面的记录一共占了多少是算得出来的。
func loneRecord(sizes []int, i int, data []byte) []byte {
	pos := 0
	for j := 0; j < i; j++ {
		pos += HeaderSize + sizes[j]
	}
	h := make([]byte, HeaderSize)
	putHeader(h, int64(pos+HeaderSize), int64(len(data)), Crc(data))
	return append(h, data...)
}

func pushRaw(t *testing.T, b *peer, vol string, body []byte) (int, []byte) {
	t.Helper()
	resp, err := http.Post(b.srv.URL+"/v1/vol/"+vol+"/append", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, reply
}

// 排在后面的批次先到了，要等前面的写完再写，不能当成「缺了一段」回绝。
func TestLaterBatchArrivingFirstWaitsItsTurn(t *testing.T) {
	_, b, vol := pair(t, nil)
	sizes := []int{700001, 5, 131072}
	data := make([][]byte, 3)
	for i := range data {
		data[i] = bytes.Repeat([]byte{byte('a' + i)}, sizes[i])
	}
	replies := make(chan int, 2)
	for _, i := range []int{2, 1} {
		go func(i int) {
			status, _ := pushRaw(t, b, vol, loneRecord(sizes, i, data[i]))
			replies <- status
		}(i)
	}
	for range 2 {
		select {
		case status := <-replies:
			t.Fatalf("排在后面的先到了却没等前面的，回了 %d", status)
		case <-time.After(150 * time.Millisecond):
		}
	}
	if status, reply := pushRaw(t, b, vol, loneRecord(sizes, 0, data[0])); status != http.StatusOK {
		t.Fatalf("第一条：回 %d %s", status, reply)
	}
	for range 2 {
		if status := <-replies; status != http.StatusOK {
			t.Fatalf("等到了轮到自己的那一批，回了 %d", status)
		}
	}
	v, _ := b.s.Get(vol)
	var off int64 // 记录头的位置
	for i, d := range data {
		got, err := v.Read(off+HeaderSize, int64(len(d)))
		if err != nil || !bytes.Equal(got, d) {
			t.Fatalf("副本上第 %d 条不对：err=%v 长度=%d", i, err, len(got))
		}
		off += int64(HeaderSize + len(d))
	}
	if v.length() != off || v.nextSeq() != 3 {
		t.Fatalf("副本的长度 %d、条数 %d 不对（应为 %d、3）", v.length(), v.nextSeq(), off)
	}
	if b.s.Behind(vol) {
		t.Fatal("没缺记录却被标成了缺了一段")
	}
}

// 等了 turnWait 还没等到前面的：才是真的缺了一段，回 409 说出自己到第几条。
func TestMissingEarlierBatchIsStillReportedStale(t *testing.T) {
	_, b, vol := pair(t, nil)
	start := time.Now()
	status, reply := pushRaw(t, b, vol, loneRecord([]int{10, 10, 10}, 3, bytes.Repeat([]byte{7}, 40)))
	if status != http.StatusConflict {
		t.Fatalf("缺了前面的记录应当回 409，回了 %d %s", status, reply)
	}
	var got struct {
		At uint64 `json:"at"`
	}
	if json.Unmarshal(reply, &got) != nil || got.At != 0 {
		t.Fatalf("409 里应当说出本机到第 0 条：%s", reply)
	}
	if time.Since(start) < turnWait {
		t.Fatal("没等前面的那一批就直接回绝了")
	}
	if !b.s.Behind(vol) {
		t.Fatal("缺了一段却没记下来")
	}
}

// 很多写入同时来、经过流水线（本机写下一批的同时上一批在落盘，副本那边也是）之后，
// 副本的文件要和主副本的一字节不差，重开之后两边都没有残尾。
func TestReplicaFileMatchesPrimaryAfterConcurrentAppends(t *testing.T) {
	a, b, vol := pair(t, nil)
	const writers, each = 12, 20
	var wg sync.WaitGroup
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				data := make([]byte, 100<<10+g*9973+i*4099)
				for k := range data {
					data[k] = byte(g + i + k)
				}
				if _, failed, err := a.s.Append(context.Background(), vol, []string{b.addr}, data); err != nil || len(failed) != 0 {
					t.Errorf("第 %d 路第 %d 条：err=%v 没推成的=%v", g, i, err, failed)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	pa, pb := filepath.Join(a.s.dir, vol+".vol"), filepath.Join(b.s.dir, vol+".vol")
	fa, err := os.ReadFile(pa)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := os.ReadFile(pb)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fa, fb) {
		t.Fatalf("主副本 %d 字节、副本 %d 字节，内容不一致", len(fa), len(fb))
	}
	if int64(len(fa)) != writers*each*HeaderSize+int64(writers)*int64(each)*(100<<10)+int64(each)*int64(writers)*(writers-1)/2*9973+int64(writers)*int64(each)*(each-1)/2*4099 {
		t.Fatalf("主副本的文件长度 %d 不对", len(fa))
	}
	va, _ := a.s.Get(vol)
	vb, _ := b.s.Get(vol)
	if va.nextSeq() != writers*each || vb.nextSeq() != writers*each {
		t.Fatalf("条数不对：主副本 %d、副本 %d", va.nextSeq(), vb.nextSeq())
	}
	// 重开两边：没有残尾要截，条数不变。
	a.shutdown()
	b.shutdown()
	for name, dir := range map[string]string{"主副本": a.s.dir, "副本": b.s.dir} {
		s, err := Open(dir, name, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		v, ok := s.Get(vol)
		if !ok || v.nextSeq() != writers*each || v.length() != int64(len(fa)) {
			t.Fatalf("%s重开之后：ok=%v 条数=%d 长度=%d（应为 %d、%d）", name, ok, v.nextSeq(), v.length(), writers*each, len(fa))
		}
	}
}
