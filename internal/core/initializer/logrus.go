package initializer

import (
	"arkos/internal/config"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// 日志颜色配置
const (
	red    = 31
	yellow = 33
	blue   = 36
	gray   = 37
)

// 全局文件句柄
var (
	currentLogFile *os.File
	fileMu         sync.Mutex
	logDir         = "log" // 日志目录
	maxAgeDays     = 30    // 日志保留天数
)

// -------------------- 自定义格式器 --------------------
type LogFormatter struct{}

func (f *LogFormatter) Format(entry *logrus.Entry) ([]byte, error) {
	var levelColor int
	switch entry.Level {
	case logrus.DebugLevel, logrus.TraceLevel:
		levelColor = gray
	case logrus.WarnLevel:
		levelColor = yellow
	case logrus.ErrorLevel, logrus.FatalLevel, logrus.PanicLevel:
		levelColor = red
	default:
		levelColor = blue
	}

	var b *bytes.Buffer
	if entry.Buffer != nil {
		b = entry.Buffer
	} else {
		b = &bytes.Buffer{}
	}

	log := config.Config.Logger
	timestamp := entry.Time.Format("2006-01-02 15:04:05")
	if entry.HasCaller() {
		funcVal := entry.Caller.Function
		fileVal := fmt.Sprintf("%s:%d", entry.Caller.File, entry.Caller.Line)
		fmt.Fprintf(b, "%s[%s] \x1b[%dm[%s]\x1b[0m %s:%s %s\n",
			log.Prefix,
			timestamp,
			levelColor,
			entry.Level.String(),
			fileVal,
			funcVal,
			entry.Message,
		)
	} else {
		fmt.Fprintf(b, "%s[%s] \x1b[%dm[%s]\x1b[0m %s\n",
			log.Prefix,
			timestamp,
			levelColor,
			entry.Level.String(),
			entry.Message,
		)
	}
	return b.Bytes(), nil
}

// -------------------- 日志文件管理 --------------------
func newDailyLogFile() *os.File {
	filename := path.Join(logDir, time.Now().Format("2006-01-02")+".log")
	_ = os.MkdirAll(path.Dir(filename), 0o755)
	f, err := os.OpenFile(filename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		panic(fmt.Sprintf("无法打开日志文件: %v", err))
	}
	return f
}

// 清理超过 maxAgeDays 的日志文件
func cleanupOldLogs() {
	_ = filepath.Walk(logDir, func(filePath string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if filepath.Ext(info.Name()) != ".log" {
			return nil
		}
		dateStr := info.Name()[:len(info.Name())-4]
		fileDate, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			return nil
		}
		if time.Since(fileDate) > (time.Hour * 24 * time.Duration(maxAgeDays)) {
			_ = os.Remove(filePath)
		}
		return nil
	})
}

// 每天凌晨切换日志文件
func scheduleDailyRotate(logger *logrus.Logger) {
	go func() {
		for {
			now := time.Now()
			next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
			time.Sleep(time.Until(next) + time.Second)

			// 创建新日志文件（旧文件不主动 close，避免写入冲突）
			newFile := newDailyLogFile()

			fileMu.Lock()
			currentLogFile = newFile
			writer := io.MultiWriter(os.Stdout, currentLogFile)
			logger.SetOutput(writer)
			logrus.SetOutput(writer) // 保证全局 logrus 同步更新
			fileMu.Unlock()

			// 清理旧日志
			cleanupOldLogs()
		}
	}()
}

// -------------------- 初始化 Logger --------------------
func InitLogger() *logrus.Logger {
	mLogger := logrus.New()
	mLogger.SetReportCaller(config.Config.Logger.ShowLine)
	mLogger.SetFormatter(&LogFormatter{})

	level, err := logrus.ParseLevel(config.Config.Logger.Level)
	if err != nil {
		level = logrus.InfoLevel
	}
	mLogger.SetLevel(level)

	// 初始化日志文件
	currentLogFile = newDailyLogFile()
	writer := io.MultiWriter(os.Stdout, currentLogFile)
	mLogger.SetOutput(writer)

	// 启动每日轮转
	scheduleDailyRotate(mLogger)

	// 设置全局 logrus
	logrus.SetOutput(writer)
	logrus.SetReportCaller(config.Config.Logger.ShowLine)
	logrus.SetFormatter(&LogFormatter{})
	logrus.SetLevel(level)

	return mLogger
}

// -------------------- 清理 --------------------
func CloseLoggers() {

}
