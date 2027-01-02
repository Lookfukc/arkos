package httpx

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// 控制台的提示文案跟着请求的语言走。代码里直接写的是中文（源文案），英文登记在 enMessages：
// 键就是那句中文；带参数的文案键是格式串本身（Invalidf），翻译后重新填参数。
// 表里没有的文案原样返回，所以漏登记只会退回中文，不会出错。
const (
	langZh = "zh"
	langEn = "en"
)

var enMessages = map[string]string{
	"操作成功": "OK",
	// 通用
	"接口不存在":       "API route not found",
	"登录已失效，请重新登录": "Your session has expired. Please sign in again.",
	"首次登录请先修改密码":  "Please change your password at first sign-in",
	"令牌无效":        "Invalid token",
	"服务内部错误":      "Internal server error",
	"请求体太大":       "Request body too large",
	"请求参数有误":      "Invalid request body",
	"令牌签名密钥没有存进去": "The token signing key could not be stored",
	// 登录与密码
	"用户名或密码错误":          "Incorrect username or password",
	"失败次数过多，请 15 分钟后再试": "Too many failed attempts. Try again in 15 minutes.",
	"账号已停用":             "Account disabled",
	"原密码不正确":            "Current password is incorrect",
	"新密码不能和原密码相同":       "The new password must differ from the current one",
	"密码不能为空":            "Password cannot be empty",
	"密码最多 72 字节":        "Password must not exceed 72 bytes",
	// 权限
	"需要超级管理员权限":      "Super admin required",
	"没有该存储桶或路径的操作权限": "No permission on this bucket or path",
	// 用户
	"角色只能是 super_admin 或 user": "Role must be super_admin or user",
	"用户编号不合法":                  "Invalid user id",
	"用户名不合法：3–32 位字母、数字、下划线、点或短横线，以字母或数字开头": "Invalid username: 3–32 characters: lowercase letters, digits, dots, underscores or hyphens; must start with a letter or digit",
	"status 只能是 0 或 1": "status must be 0 or 1",
	"不能修改自己的角色":        "You can't change your own role",
	"不能停用自己":           "You can't disable yourself",
	"不能删除自己":           "You can't delete yourself",
	"至少要留一个启用的超级管理员":   "At least one enabled super admin must remain",
	// 用户组
	"用户组名称不能为空且不超过 64 个字": "Group name is required and must not exceed 64 characters",
	"副本数必须在 1 到 3 之间":     "Replica count must be between 1 and 3",
	"节点不存在":               "Node not found",
	"这么做之后有投票权的节点只剩两台：再停任何一台，整个集群都读写不了，直到它回来。建议先把新的节点加进来": "Only two voting nodes would be left: if either one stops, the whole cluster can't be read or written until it comes back. Add a new node first",
	"用户组编号不合法":          "Invalid group id",
	"成员里有找不到的用户，请刷新后重试": "A member no longer exists. Refresh and try again",
	"超级管理员不能加入用户组：%s":   "Super admins can't join groups: %s",
	// 用户组的界面限制
	"不认识的限制项：%s":        "Unknown restriction: %s",
	"你所在的用户组不允许上传文件":    "A group you belong to doesn't allow uploading files",
	"你所在的用户组不允许新建文件夹":   "A group you belong to doesn't allow creating folders",
	"你所在的用户组不允许删除文件":    "A group you belong to doesn't allow deleting files",
	"你所在的用户组不允许生成分享链接":  "A group you belong to doesn't allow creating share links",
	"你所在的用户组不允许生成上传链接":  "A group you belong to doesn't allow creating upload links",
	"你所在的用户组不允许复制或移动文件": "A group you belong to doesn't allow copying or moving files",
	// 访问密钥
	"至少给一条授权":                          "Provide at least one grant",
	"权限只能是 readonly、readwrite 或 admin": "Permission must be readonly, readwrite or admin",
	"授权里要填桶名，全部桶填 *":                   "Each grant needs a bucket; use * for all buckets",
	"前缀里不能有反斜杠，也不能超过 1024 字节":          "A prefix can't contain backslashes or exceed 1024 bytes",
	"桶填 * 时前缀必须留空；只授权某个前缀请填具体的桶名":      "The prefix must be empty when the bucket is *; to grant a prefix, name a specific bucket",
	"授权里的桶名不合法：%s":                     "Invalid bucket name in grants: %s",
	"授权太多，一个密钥最多 64 条":                 "Too many grants: a key can have at most 64",
	"过期时间必须晚于现在":                       "Expiry must be in the future",
	"普通用户和用户组的授权最多到读写；管理权限只属于超级管理员":    "Users and groups can be granted at most read-write; admin belongs to super admins only",
	"名称不能为空，且不超过 64 个字符":               "Name is required and must not exceed 64 characters",
	"名称不超过 64 个字符":                     "Name must not exceed 64 characters",
	"密钥的授权超出了你自己的权限范围":                 "The key's grants exceed your own permissions",
	"只能修改自己名下的密钥":                      "You can only edit your own keys",
	"只能删除自己名下的密钥":                      "You can only delete your own keys",
	"这把密钥是被超级管理员停用的，重新启用要找超级管理员":       "This key was disabled by a super admin; ask a super admin to enable it again",
	"这把密钥的有效期是超级管理员设的，只能缩短，不能取消":       "This key's expiry was set by a super admin; it can only be shortened, not removed",
	"密钥的授权超出了你现在的权限，改小之后才能启用":          "The key's grants exceed your current permissions; narrow them before enabling it",
	// 存储桶
	"容量配额不能为负数":                   "Quota can't be negative",
	"请给出 publicRead 或 quotaBytes": "Provide publicRead or quotaBytes",
	"桶名不合法：3–63 位小写字母、数字、点和连字符，头尾须为字母或数字": "Invalid bucket name: 3–63 lowercase letters, digits, dots or hyphens, starting and ending with a letter or digit",
	"桶不存在":  "Bucket not found",
	"桶已存在":  "Bucket already exists",
	"桶不是空的": "Bucket is not empty",
	"存储桶容量不足：已用 %s，配额 %s，这次还要多占 %s": "Bucket quota exceeded: %s used, %s quota, %s more needed",
	"存储桶已超出容量配额":                    "Bucket quota exceeded",
	// 对象
	"目录名不能为空":                             "Folder name is required",
	"目录名不能为空，也不能含有连续的 /":                  "Folder name is required and can't contain consecutive slashes",
	"prefix 太长":                           "prefix is too long",
	"limit 须是 1–%d 的整数":                   "limit must be an integer from 1 to %d",
	"没有选择要删除的对象":                          "Nothing selected to delete",
	"一次最多删除 %d 项":                         "At most %d items can be deleted at once",
	"对象不存在":                               "Object not found",
	"method 只支持 GET 或 PUT":                "method must be GET or PUT",
	"disposition 只支持 inline 或 attachment": "disposition must be inline or attachment",
	"有效期最长 7 天":                           "Links expire after at most 7 days",
	"下载凭证无效或已过期，请刷新页面后重试":                 "The download ticket is invalid or expired. Refresh the page and try again",
	"没有收到文件（表单字段名应为 file）":                "No file received (the form field must be named file)",
	"名称已被占用":                              "Name already taken",
	// 分片上传
	"partNumber 不合法":             "Invalid partNumber",
	"上传分片必须带 Content-Length":     "Uploading a part requires Content-Length",
	"Content-MD5 不是合法的 base64 值": "Content-MD5 is not valid base64",
	"上传任务不存在或已结束":                "The upload doesn't exist or has already finished",
	"还没有上传任何分片":                  "No parts have been uploaded",
	"第 %d 片不存在，或分片标识对不上":         "Part %d is missing, or its ETag doesn't match",
	"分片不存在，或分片标识与上传结果对不上":        "Part missing, or its ETag doesn't match the uploaded one",
	"分片必须按编号从小到大排列":              "Parts must be ordered by part number",
	"除最后一片外，每个分片不能小于 5 MB":       "Every part except the last must be at least 5 MB",
	"文件内容与声明的校验值不一致":             "Content doesn't match the declared checksum",
	"上传内容不完整，请重试":                "Upload body incomplete. Try again",
	// 报表
	"开始日期不对：请写成 YYYY-MM-DD":                         "Invalid start date: use YYYY-MM-DD",
	"时间范围不对：结束日期写成 YYYY-MM-DD，开始不能晚于结束，一次最多看 366 天": "Invalid range: the end date must be YYYY-MM-DD, the start can't be after the end, and a range covers at most 366 days",
	// 其它
	"参数不合法":    "Invalid argument",
	"记录不存在":    "Record not found",
	"处理超时，请重试": "Timed out. Try again",
	"集群现在选不出主节点，读写都暂时不可用：等停掉的节点回来后重试": "The cluster can't elect a leader right now, so reads and writes are unavailable until the stopped node comes back. Try again after that",
	"集群还在启动，稍后重试":                "The cluster is still starting. Try again shortly",
	"这个桶的数据正在换分区，稍后重试":           "This bucket is being moved to another shard. Try again shortly",
	"本机磁盘剩余空间不足，暂停接收上传：清理出空间后重试": "The node is running out of disk space and refuses uploads: free some space and retry",
}

// HasEnglish 报告这句中文文案有没有登记英文。管理接口的测试用它兜底检查新加的提示没漏登记。
func HasEnglish(msg string) bool {
	_, ok := enMessages[msg]
	return ok
}

// Translate 把文案换成指定语言的版本；没有登记的原样返回。
func Translate(lang, msg string) string {
	if lang != langEn {
		return msg
	}
	if s, ok := enMessages[msg]; ok {
		return s
	}
	return msg
}

// Lang 判断这次响应用哪种语言：控制台的每个请求都带 X-Lang，以它为准；
// 没带的（curl、脚本）看 Accept-Language 里排在最前的语言。除了英文都按中文。
func Lang(c *gin.Context) string {
	if lang, ok := primaryLanguage(c.GetHeader("X-Lang")); ok {
		if lang == langEn {
			return langEn
		}
		return langZh
	}
	if lang, _ := preferredLanguage(c.GetHeader("Accept-Language")); lang == langEn {
		return langEn
	}
	return langZh
}

// primaryLanguage 取语言标签的主语言部分（zh-CN → zh）。空标签返回 ok=false。
func primaryLanguage(tag string) (string, bool) {
	tag = strings.TrimSpace(tag)
	if tag == "" || tag == "*" {
		return "", false
	}
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	return strings.ToLower(tag), true
}

// preferredLanguage 从 Accept-Language 里挑权重最高的一档（zh-CN,zh;q=0.9,en;q=0.8 → zh）。
func preferredLanguage(header string) (string, bool) {
	best, bestQ, found := "", -1.0, false
	for _, part := range strings.Split(header, ",") {
		tag, params, _ := strings.Cut(part, ";")
		q := 1.0
		if p, ok := strings.CutPrefix(strings.TrimSpace(params), "q="); ok {
			if v, err := strconv.ParseFloat(strings.TrimSpace(p), 64); err == nil {
				q = v
			}
		}
		lang, ok := primaryLanguage(tag)
		if ok && q > bestQ {
			best, bestQ, found = lang, q, true
		}
	}
	return best, found
}

// NewErrorf 和 NewError 一样，只是文案里带参数：format 既是给中文用户看的格式串，也是查英文表的键。
func NewErrorf(status int, format string, args ...any) *Error {
	return &Error{Status: status, Msg: fmt.Sprintf(format, args...), key: format, args: args}
}

// Invalidf 是带参数的参数校验错误。
func Invalidf(format string, args ...any) *Error {
	return NewErrorf(http.StatusBadRequest, format, args...)
}
