package vo

// ChunkUploadTask 分片上传任务
type ChunkUploadTask struct {
	UploadID    string `json:"uploadId"`    // 任务标识，断点续传凭据
	FileName    string `json:"fileName"`    // 原始文件名
	FileSize    int64  `json:"fileSize"`    // 文件总大小
	ChunkSize   int64  `json:"chunkSize"`   // 每片大小
	TotalChunks int    `json:"totalChunks"` // 总分片数
	BizType     string `json:"bizType"`     // 业务类型
	MediaType   string `json:"mediaType"`   // 媒体类型 image/video/audio/file
	Uploaded    int    `json:"uploaded"`    // 已传分片数，复用任务时非零
}

// UploadProgress 分片上传进度，缺失列表供断点续传补传
type UploadProgress struct {
	UploadID      string  `json:"uploadId"`
	Uploaded      int     `json:"uploaded"`
	Total         int     `json:"total"`
	Percentage    float64 `json:"percentage"`
	Completed     bool    `json:"completed"`
	MissingChunks []int   `json:"missingChunks"`
}
