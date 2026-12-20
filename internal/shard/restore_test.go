package shard

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// errReader 读它就报错：用来证明 Restore 有没有去读快照的内容。
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read past the snapshot header") }

// snapshotHead 拼一份快照流开头的 24 个字节（记号、分区编号、位置），后面不接内容。
func snapshotHead(id, index uint64) []byte {
	head := make([]byte, 24)
	copy(head, snapMagic)
	binary.BigEndian.PutUint64(head[8:], id)
	binary.BigEndian.PutUint64(head[16:], index)
	return head
}

// 节点启动的时候 Raft 库总会把最新的一份快照交给 Restore。本机的数据不比它旧的话只看文件头、不读内容：
// 分区大了之后一份快照上 GB（2026-12-20 实测 1.9 GB 读一遍 12 秒），节点要等这么久才能对外服务。
func TestRestoreDoesNotReadTheBodyWhenLocalDataIsNotOlder(t *testing.T) {
	_, all := openThree(t)
	eng := all[0].m.Engine()
	cur := eng.Marker(letters.ID)
	if cur == 0 {
		t.Fatal("the shard has no position yet")
	}
	for _, index := range []uint64{cur, cur - 1} {
		id, now, err := eng.Restore(letters, io.MultiReader(bytes.NewReader(snapshotHead(letters.ID, index)), errReader{}))
		if err != nil || id != letters.ID || now != cur {
			t.Fatalf("snapshot at %d: id=%d now=%d err=%v, want id=%d now=%d and no error", index, id, now, err, letters.ID, cur)
		}
	}
	// 快照比本机的新的话才读内容（这里的内容读不了，所以应该报错，而不是当作恢复好了）。
	if _, _, err := eng.Restore(letters, io.MultiReader(bytes.NewReader(snapshotHead(letters.ID, cur+1)), errReader{})); err == nil {
		t.Fatal("a newer snapshot was not read")
	}
}
