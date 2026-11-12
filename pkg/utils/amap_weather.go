package utils

import (
	"arkos/internal/config"
	"encoding/json"
	"fmt"
	"time"
)

// 高德天气查询，adcode 行政区划码定位，按城市维度缓存由调用方负责
// 免费额度个人认证 5000 次/月，靠服务端缓存把调用量压到城市数级

// amapWeatherResp 高德天气接口响应
type amapWeatherResp struct {
	Status string `json:"status"`
	Count  string `json:"count"`
	Lives  []struct {
		Province      string `json:"province"`
		City          string `json:"city"`
		Weather       string `json:"weather"`       // 天气现象 晴/多云/小雨
		Temperature   string `json:"temperature"`   // 实况温度
		Winddirection string `json:"winddirection"` // 风向
		Windpower     string `json:"windpower"`     // 风力
		Humidity      string `json:"humidity"`      // 湿度
		ReportTime    string `json:"reporttime"`
	} `json:"lives"`
	Forecasts []struct {
		City       string `json:"city"`
		Adcode     string `json:"adcode"`
		Province   string `json:"province"`
		ReportTime string `json:"reporttime"`
		Casts      []struct {
			Date           string `json:"date"`
			Week           string `json:"week"`
			DayWeather     string `json:"dayweather"`
			NightWeather   string `json:"nightweather"`
			DayTemp        string `json:"daytemp"`
			NightTemp      string `json:"nighttemp"`
			DayWind        string `json:"daywind"`
			NightWind      string `json:"nightwind"`
			DayWindPower   string `json:"daypower"`
			NightWindPower string `json:"nightpower"`
		} `json:"casts"`
	} `json:"forecasts"`
}

// AmapWeather 天气数据的内部统一结构，services 层只用这个
type AmapWeather struct {
	City         string // 城市名
	Province     string // 省份
	DayWeather   string // 白天天气现象
	NightWeather string // 夜间天气现象
	DayTemp      int    // 白天温度
	NightTemp    int    // 夜间温度
	Humidity     string // 湿度，实况
	ReportTime   string // 数据时间
}

// amapKey 取高德 key，安卓优先，兼容只配了一端的情况
func amapKey() string {
	w := config.Config.Weather
	if w.AndroidAPIKey != "" {
		return w.AndroidAPIKey
	}
	return w.IOSAPIKey
}

// FetchAmapWeather 查指定 adcode 的今天与预报，经纬度版可先用逆地理换 adcode
// extensions=base 实况带湿度，all 带 4 天预报，这里取 all 一次拿全
func FetchAmapWeather(adcode string) (*AmapWeather, error) {
	key := amapKey()
	if key == "" {
		return nil, fmt.Errorf("高德天气 key 未配置")
	}
	api := fmt.Sprintf(
		"https://restapi.amap.com/v3/weather/weatherInfo?key=%s&city=%s&extensions=all",
		key, adcode)
	body, err := httpGetWithTimeout(api)
	if err != nil {
		return nil, fmt.Errorf("请求高德天气失败: %w", err)
	}
	var resp amapWeatherResp
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析高德天气失败: %w", err)
	}
	if resp.Status != "1" || len(resp.Forecasts) == 0 || len(resp.Forecasts[0].Casts) == 0 {
		return nil, fmt.Errorf("高德天气返回空，adcode=%s", adcode)
	}

	f := resp.Forecasts[0]
	today := f.Casts[0]
	dayTemp := atoiDefault(today.DayTemp)
	nightTemp := atoiDefault(today.NightTemp)

	// 湿度只有实况接口有，单独补一次 base；失败不阻断，留空
	humidity := ""
	if baseBody, bErr := httpGetWithTimeout(fmt.Sprintf(
		"https://restapi.amap.com/v3/weather/weatherInfo?key=%s&city=%s&extensions=base", key, adcode)); bErr == nil {
		var base amapWeatherResp
		if jErr := json.Unmarshal(baseBody, &base); jErr == nil && base.Status == "1" && len(base.Lives) > 0 {
			humidity = base.Lives[0].Humidity
		}
	}

	return &AmapWeather{
		City: f.City, Province: f.Province,
		DayWeather: today.DayWeather, NightWeather: today.NightWeather,
		DayTemp: dayTemp, NightTemp: nightTemp,
		Humidity:   humidity,
		ReportTime: today.Date,
	}, nil
}

// atoiDefault 字符串转 int，失败返回 0
func atoiDefault(s string) int {
	n := 0
	neg := false
	for i, r := range s {
		if i == 0 && r == '-' {
			neg = true
			continue
		}
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	if neg {
		return -n
	}
	return n
}

// weatherCacheTTL 天气缓存时长
const weatherCacheTTL = 30 * time.Minute

// FetchAmapWeatherCached 带缓存的天气查询，按 adcode 维度缓存 30 分钟
// 推荐与刷新共用，把免费额度消耗压到城市数乘每天 48 次
func FetchAmapWeatherCached(adcode string) (*AmapWeather, error) {
	key := "arkos:weather:" + adcode
	if raw, err := Get(key); err == nil && raw != "" {
		var w AmapWeather
		if jErr := json.Unmarshal([]byte(raw), &w); jErr == nil {
			return &w, nil
		}
	}
	w, err := FetchAmapWeather(adcode)
	if err != nil {
		return nil, err
	}
	if data, mErr := json.Marshal(w); mErr == nil {
		_ = Set(key, string(data), weatherCacheTTL)
	}
	return w, nil
}
