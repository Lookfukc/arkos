package root

import (
	"bytes"
	"testing"
)

// 根分区管的键范围是 [0x00, 'o')（shard.Range.bounds）。根分区的键第一个字节要是排到了 'o' 之后，
// 状态机一写就会报「要写分区范围之外的键」，整个副本停机——所以每加一种键都要过这一关。
func TestKeyPrefixesStayInRootRange(t *testing.T) {
	kinds := map[string]byte{
		"桶": kBucket, "桶名": kBName, "账号": kAdmin, "登录名": kAName, "用户组": kGroup, "组名": kGName,
		"组成员": kMember, "所在组": kInGroup, "访问密钥": kKey, "会话": kSession, "某人的会话": kSessBy,
		"设置": kSetting, "节点": kNode, "分区": kShard, "卷": kVolume, "登录记录": kLogin, "某人的登录记录": kLoginBy,
		"操作记录": kOp, "某人的操作记录": kOpBy, "流量": kTraffic, "流量明细": kTrafficBy, "上传索引": kUpload, "计数器": kCount,
	}
	seen := map[byte]string{}
	for name, k := range kinds {
		if k == 0 || k >= 'o' {
			t.Errorf("「%s」的键第一个字节是 0x%02X，不在根分区的范围 [0x00, 'o') 里", name, k)
		}
		if other, dup := seen[k]; dup {
			t.Errorf("「%s」和「%s」的键第一个字节都是 0x%02X，撞了", other, name, k)
		}
		seen[k] = name
	}
}

// 桶的键是「B + 桶名 + 0」：桶名里不会有 0，所以谁也不是谁的前缀，按前缀列举桶的时候不会串。
func TestBucketKeysAreNotPrefixesOfEachOther(t *testing.T) {
	names := []string{"a", "ab", "abc", "b", "x", "a-b", "a.b"}
	for i, a := range names {
		for j, b := range names {
			x, y := bucketKey(a), bucketKey(b)
			if (string(x) == string(y)) != (i == j) {
				t.Errorf("桶 %q 和 %q 的键一样：%x", a, b, x)
			}
			if i != j && bytes.HasPrefix(x, y) {
				t.Errorf("桶 %q 的键 %x 是桶 %q 的键 %x 的前缀", a, x, b, y)
			}
		}
	}
}
