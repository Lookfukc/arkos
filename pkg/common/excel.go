package common

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tealeg/xlsx"
)

// 生成io.ReadSeeker  参数 titleList 为Excel表头，dataList 为数据

func ToExcel(titleList []string, dataList []interface{}) (content io.ReadSeeker) {
	// 生成一个新的文件
	file := xlsx.NewFile()
	// 添加sheet页
	sheet, _ := file.AddSheet("Sheet1")
	// 插入表头
	titleRow := sheet.AddRow()
	for _, v := range titleList {
		cell := titleRow.AddCell()
		cell.Value = v
	}
	// 插入内容
	//for _, v := range dataList {
	//	row := sheet.AddRow()
	//	userExcel := v.(*timing.SysUserExcel) // 断言为 SysUserExcel 类型
	//	row.AddCell().Value = userExcel.UserName
	//	row.AddCell().Value = fmt.Sprintf("%d", userExcel.Age)
	//	row.AddCell().Value = userExcel.Phone
	//	row.AddCell().Value = userExcel.Email
	//	row.AddCell().Value = userExcel.Avatar
	//	row.AddCell().Value = fmt.Sprintf("%d", userExcel.Status)
	//	global.Log.Info("v:", v)
	//}
	// 插入内容
	for _, v := range dataList {
		row := sheet.AddRow()
		// 使用反射获取结构体的值
		val := reflect.ValueOf(v).Elem()
		for i := 0; i < val.NumField(); i++ {
			// 获取字段的值
			fieldValue := val.Field(i).Interface()
			// 将字段值添加到当前行
			cell := row.AddCell()
			cell.Value = fmt.Sprintf("%v", fieldValue)
		}
	}
	var buffer bytes.Buffer
	_ = file.Write(&buffer)
	content = bytes.NewReader(buffer.Bytes())
	return
}

// 向前端返回Excel文件
// 参数 content 为上面生成的io.ReadSeeker， fileTag 为返回前端的文件名

func ResponseXls(c *gin.Context, content io.ReadSeeker, fileTag string) {
	fileName := fmt.Sprintf("%s%s%s.xlsx", NowTime(), `-`, fileTag)
	c.Writer.Header().Add("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, fileName))
	c.Writer.Header().Add("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	http.ServeContent(c.Writer, c.Request, fileName, time.Now(), content)
}

func NowTime() string {
	return time.Now().Format("2006-01-02 15:04:05")
}
