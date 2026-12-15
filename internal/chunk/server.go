package chunk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
)

// Handler 返回挂在内部端口上的块接口，只给集群里的其它节点用：
//
//	GET                    /v1/chunk/{id}?size=N   取一块
//	PUT                    /v1/chunk/{id}?size=N   推一块过来（发送方已经算好编号，这里收完再校验一遍）
//	PUT /v1/chunk/stream（编号和长度写在尾部）     推一块还不知道编号的数据：发送方边收边推，收完才知道编号
//	DELETE                 /v1/chunk/{id}          删一块
func (s *Store) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/chunk/{id}", s.serveGet)
	mux.HandleFunc("PUT /v1/chunk/{id}", s.servePut)
	mux.HandleFunc("PUT /v1/chunk/stream", s.serveStream)
	mux.HandleFunc("DELETE /v1/chunk/{id}", s.serveDelete)
	return mux
}

// authorized 判断这个请求是不是集群里的节点发的。
func (s *Store) authorized(r *http.Request) bool { return CheckSecret(r, s.secret) }

// sizeParam 取 ?size=N。没带时回 -1。
func sizeParam(r *http.Request) (int64, error) {
	raw := r.URL.Query().Get("size")
	if raw == "" {
		return -1, nil
	}
	return strconv.ParseInt(raw, 10, 64)
}

func (s *Store) servePut(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "密钥不对", http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	size, err := sizeParam(r)
	if err != nil || !ValidID(id) || size < 0 {
		http.Error(w, "块编号或长度不合法", http.StatusBadRequest)
		return
	}
	if err := s.Keep(r.Context(), Spec{ID: id, Size: size}, r.Body); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveStream 收一块边收边推来的数据。和 PUT /v1/chunk/{id} 的区别是来的时候还不知道这一块的编号，
// 所以不能一开始就查「本机是不是已经有了」，只能收完、和尾部报的编号核对之后再查（见 adopt）。
func (s *Store) serveStream(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "密钥不对", http.StatusUnauthorized)
		return
	}
	tmp, spec, err := s.stash(r.Context(), r.Body, -1, "")
	if err != nil {
		s.fail(w, err)
		return
	}
	size, _ := strconv.ParseInt(r.Trailer.Get(ChunkSizeHeader), 10, 64)
	if r.Trailer.Get(ChunkIDHeader) != spec.ID || size != spec.Size {
		_ = os.Remove(tmp)
		s.fail(w, &corruptError{spec.ID, "尾部报的编号或长度和收到的不一样"})
		return
	}
	if err := s.adopt(tmp, spec); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// fail 按错误的性质回应：数据校验不过回 422（对端据此把这份标成坏副本）；请求被取消不算故障；其它记日志后回 500。
func (s *Store) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrCorrupt):
		http.Error(w, "数据块校验失败", statusCorrupt)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "请求已取消", http.StatusRequestTimeout)
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		// 对方没把数据送完就不送了（上传被客户端取消时会这样），不是本机的故障，不用记错误日志
		s.log.Debug("对方没有把数据送完", "err", err)
		http.Error(w, "数据没有送完", http.StatusBadRequest)
	case errors.Is(err, os.ErrNotExist):
		http.Error(w, "没有这块数据", http.StatusNotFound)
	default:
		s.log.Error("处理数据块请求失败", "err", err)
		http.Error(w, "处理数据块请求失败", http.StatusInternalServerError)
	}
}

func (s *Store) serveGet(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "密钥不对", http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	size, err := sizeParam(r)
	if err != nil || !ValidID(id) {
		http.Error(w, "块编号或长度不合法", http.StatusBadRequest)
		return
	}
	path := s.Path(id)
	st, err := os.Stat(path)
	if err != nil {
		http.Error(w, "没有这块数据", http.StatusNotFound)
		return
	}
	if size >= 0 && size != st.Size() {
		// 本机这份和对方要的对不上，明说，让对方换一个副本
		http.Error(w, "本机的这一份长度不对", statusCorrupt)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	if _, err := io.Copy(w, f); err != nil && !errors.Is(err, os.ErrClosed) {
		s.log.Debug("送数据块中断", "id", id, "err", err)
	}
}

func (s *Store) serveDelete(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "密钥不对", http.StatusUnauthorized)
		return
	}
	if err := s.Remove(r.PathValue("id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
