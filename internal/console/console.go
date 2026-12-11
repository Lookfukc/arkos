// Package console 提供控制台的静态页面（前端的构建产物），编译时嵌进二进制，
// 所以镜像里只需要一个可执行文件。构建产物放在本包的 dist/ 下，由 web/ 里的构建脚本生成。
package console

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var dist embed.FS

// distFS 是去掉 dist/ 这一层后的文件系统；前端还没构建时它只有一个占位文件。
var distFS = func() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // embed 保证目录存在，走到这里说明代码写错了
	}
	return sub
}()

// Ready 报告控制台页面是否已经构建进来。没有的话启动日志会提示，打开页面只会看到一句说明。
func Ready() bool { _, err := fs.Stat(distFS, "index.html"); return err == nil }

// Handler 返回控制台页面的处理函数。
func Handler() http.Handler { return handler(distFS, Ready()) }

// handler 用给定的文件系统装出处理函数：静态文件原样返回，其余路径都回 index.html 交给前端路由。
func handler(fsys fs.FS, ready bool) http.Handler {
	files := http.FileServerFS(fsys)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ready {
			http.Error(w, "控制台页面还没有构建：在 web/ 目录里执行 npm install 和 npm run build，然后重新编译 arkos。\n", http.StatusServiceUnavailable)
			return
		}
		upath := path.Clean("/" + r.URL.Path)
		// 先判断是不是目录：文件系统里目录不一定是现成的条目（也可能只是路径的前缀），所以用 isDir 探。
		// 注意带不带斜杠要看原始地址——path.Clean 会把结尾的斜杠抹掉。
		switch {
		case upath == "/":
			// 首页，往下走。
		case isDir(fsys, strings.Trim(upath, "/")):
			// 目录不给列表：带着斜杠的目录地址直接 404，其余交给前端路由。
			if strings.HasSuffix(r.URL.Path, "/") {
				http.NotFound(w, r)
				return
			}
		default:
			if f, err := fsys.Open(strings.Trim(upath, "/")); err == nil {
				f.Close()
				// /assets/ 下的文件名带内容哈希，内容变了名字就变，可以放心长缓存。
				if strings.HasPrefix(upath, "/assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				files.ServeHTTP(w, r)
				return
			}
			if strings.Contains(path.Base(upath), ".") {
				// 带扩展名却不存在：多半是旧页面在请求已经换掉的资源文件。回 404 让前端知道该刷新了，
				// 不能回首页——浏览器会把一段网页当脚本或样式去解析。
				http.NotFound(w, r)
				return
			}
		}
		// 首页不缓存：发了新版立刻生效，不会停在旧页面上。
		w.Header().Set("Cache-Control", "no-store")
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/"
		files.ServeHTTP(w, r2)
	})
}

// isDir 报告 name 是不是目录：先按目录列一下；列不出来（有些文件系统里目录只是别的前缀，
// 没有自己的条目）就看看它底下有没有文件。
func isDir(fsys fs.FS, name string) bool {
	if _, err := fs.ReadDir(fsys, name); err == nil {
		return true
	}
	entries, err := fs.Glob(fsys, name+"/*")
	return err == nil && len(entries) > 0
}
