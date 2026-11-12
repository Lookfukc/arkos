package utils

import (
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/mssola/useragent"
)

// IPInfo API 响应结构
type IPInfo struct {
	Country     string `json:"country"`
	CountryCode string `json:"countryCode"`
	Region      string `json:"region"`
	RegionName  string `json:"regionName"`
	City        string `json:"city"`
	Status      string `json:"status"`
}

// GetIpLocation 获取ip归属地
func GetIpLocation(ip string) string {
	// 1. 检查是否为本地地址
	if isLocalhost(ip) {
		return "本地地址"
	}

	// 2. 检查是否为内网地址
	if isPrivateIP(ip) {
		return "内网地址"
	}

	// 3. 调用外部 API 查询公网 IP
	return queryPublicIP(ip)
}

// isLocalhost 判断是否为本地地址
func isLocalhost(ip string) bool {
	localhost := []string{
		"127.0.0.1",
		"localhost",
		"::1",
		"0.0.0.0",
	}

	for _, local := range localhost {
		if strings.EqualFold(ip, local) {
			return true
		}
	}

	return false
}

// isPrivateIP 判断是否为内网IP
func isPrivateIP(ip string) bool {
	// 解析IP
	parsedIP := net.ParseIP(ip)
	if parsedIP == nil {
		return false
	}

	// 定义内网 IP 段
	privateIPBlocks := []string{
		"10.0.0.0/8",     // A类内网
		"172.16.0.0/12",  // B类内网
		"192.168.0.0/16", // C类内网
		"169.254.0.0/16", // 链路本地地址
		"fc00::/7",       // IPv6 唯一本地地址
		"fe80::/10",      // IPv6 链路本地地址
	}

	for _, block := range privateIPBlocks {
		_, subnet, err := net.ParseCIDR(block)
		if err != nil {
			continue
		}
		if subnet.Contains(parsedIP) {
			return true
		}
	}

	return false
}

// queryPublicIP 查询公网IP归属地
func queryPublicIP(ip string) string {
	url := fmt.Sprintf("http://ip-api.com/json/%s?lang=zh-CN", ip)

	resp, err := http.Get(url)
	if err != nil {
		return "未知"
	}
	defer resp.Body.Close()

	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return "未知"
	}

	var data IPInfo
	err = json.Unmarshal(body, &data)
	if err != nil {
		return "未知"
	}

	// 检查查询状态
	if data.Status != "success" {
		return "未知"
	}

	// 优先返回：国家-省份-城市
	if data.City != "" {
		if data.RegionName != "" && data.RegionName != data.City {
			return fmt.Sprintf("%s %s %s", data.Country, data.RegionName, data.City)
		}
		return fmt.Sprintf("%s %s", data.Country, data.City)
	}

	// 如果没有城市信息，返回国家
	if data.Country != "" {
		return data.Country
	}

	return "未知"
}

// ParseUserAgent 解析 UA 为浏览器与操作系统
func ParseUserAgent(ua string) (browser, platform string) {
	parsed := useragent.New(ua)
	name, version := parsed.Browser()
	browser = name + " " + version
	platform = parsed.Platform()
	if len(browser) > 64 {
		browser = browser[:64]
	}
	if len(platform) > 64 {
		platform = platform[:64]
	}
	return
}

// DeviceTypeFromUA 从 UA 推断设备类型 返回 PC 或 Mobile
func DeviceTypeFromUA(ua string) string {
	if useragent.New(ua).Mobile() {
		return "Mobile"
	}
	return "PC"
}

// ParseBrowser 解析 User-Agent 获取浏览器信息
func ParseBrowser(userAgent string) string {
	ua := strings.ToLower(userAgent)
	if strings.Contains(ua, "edg") {
		return "Edge"
	} else if strings.Contains(ua, "chrome") {
		return "Chrome"
	} else if strings.Contains(ua, "safari") && !strings.Contains(ua, "chrome") {
		return "Safari"
	} else if strings.Contains(ua, "firefox") {
		return "Firefox"
	}
	return "其他浏览器"
}

// GetLocalIP 获取P
func GetLocalIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "127.0.0.1"
	}

	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && !ipnet.IP.IsLinkLocalUnicast() {
			if ipnet.IP.To4() != nil {
				return ipnet.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

// GetRequestIP 获取请求IP
func GetRequestIP(c *gin.Context) string {
	host := c.Request.Host
	if strings.Contains(host, ":") {
		h, _, err := net.SplitHostPort(host)
		if err == nil {
			return h
		}
	}
	return host
}
