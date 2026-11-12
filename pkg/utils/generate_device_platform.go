package utils

import (
	"crypto/md5"
	"fmt"
	"regexp"
	"strings"
)

// GenerateDeviceID 生成设备唯一标识
// 基于 userID + platform + userAgent + IP 生成
func GenerateDeviceID(userID uint64, platform, userAgent, ip string) string {
	raw := fmt.Sprintf("%d-%s-%s-%s", userID, platform, userAgent, ip)
	hash := md5.Sum([]byte(raw))
	return fmt.Sprintf("%x", hash)[:16] // 取前16位
}

// ParseDeviceName 从 User-Agent 中解析设备名称
func ParseDeviceName(userAgent, platform string) string {
	switch platform {
	case "ios":
		return parseIOSDevice(userAgent)
	case "android":
		return parseAndroidDevice(userAgent)
	case "pc":
		return parsePCDevice(userAgent)
	case "miniprogram":
		return "微信小程序"
	default:
		return "未知设备"
	}
}

// parseIOSDevice 解析iOS设备
func parseIOSDevice(userAgent string) string {
	ua := userAgent

	// iPad 设备
	if strings.Contains(ua, "iPad") {
		// iPad Pro
		if strings.Contains(ua, "iPad13,") {
			return "iPad Pro"
		}
		// iPad Air
		if strings.Contains(ua, "iPad13,1") || strings.Contains(ua, "iPad13,2") {
			return "iPad Air"
		}
		// iPad mini
		if strings.Contains(ua, "iPad14,1") || strings.Contains(ua, "iPad14,2") {
			return "iPad mini"
		}
		return "iPad"
	}

	// iPhone 设备 - 通过 UA 中的型号识别
	if strings.Contains(ua, "iPhone") {
		// iPhone 15 系列
		if strings.Contains(ua, "iPhone16,") {
			if strings.Contains(ua, "iPhone16,1") {
				return "iPhone 15 Pro"
			} else if strings.Contains(ua, "iPhone16,2") {
				return "iPhone 15 Pro Max"
			} else if strings.Contains(ua, "iPhone15,4") {
				return "iPhone 15 Plus"
			} else if strings.Contains(ua, "iPhone15,5") {
				return "iPhone 15"
			}
			return "iPhone 15"
		}

		// iPhone 14 系列
		if strings.Contains(ua, "iPhone15,") || strings.Contains(ua, "iPhone14,") {
			if strings.Contains(ua, "iPhone15,3") {
				return "iPhone 14 Pro Max"
			} else if strings.Contains(ua, "iPhone15,2") {
				return "iPhone 14 Pro"
			} else if strings.Contains(ua, "iPhone14,3") {
				return "iPhone 14 Plus"
			} else if strings.Contains(ua, "iPhone14,7") {
				return "iPhone 14"
			}
			return "iPhone 14"
		}

		// iPhone 13 系列
		if strings.Contains(ua, "iPhone14,") {
			if strings.Contains(ua, "iPhone14,3") {
				return "iPhone 13 Pro Max"
			} else if strings.Contains(ua, "iPhone14,2") {
				return "iPhone 13 Pro"
			} else if strings.Contains(ua, "iPhone14,5") {
				return "iPhone 13"
			} else if strings.Contains(ua, "iPhone14,4") {
				return "iPhone 13 mini"
			}
			return "iPhone 13"
		}

		// iPhone 12 系列
		if strings.Contains(ua, "iPhone13,") {
			if strings.Contains(ua, "iPhone13,4") {
				return "iPhone 12 Pro Max"
			} else if strings.Contains(ua, "iPhone13,3") {
				return "iPhone 12 Pro"
			} else if strings.Contains(ua, "iPhone13,2") {
				return "iPhone 12"
			} else if strings.Contains(ua, "iPhone13,1") {
				return "iPhone 12 mini"
			}
			return "iPhone 12"
		}

		// iPhone 11 系列
		if strings.Contains(ua, "iPhone12,") {
			if strings.Contains(ua, "iPhone12,5") {
				return "iPhone 11 Pro Max"
			} else if strings.Contains(ua, "iPhone12,3") {
				return "iPhone 11 Pro"
			} else if strings.Contains(ua, "iPhone12,1") {
				return "iPhone 11"
			}
			return "iPhone 11"
		}

		// iPhone XS/XR 系列
		if strings.Contains(ua, "iPhone11,") {
			if strings.Contains(ua, "iPhone11,8") || strings.Contains(ua, "iPhone11,6") {
				return "iPhone XS Max"
			} else if strings.Contains(ua, "iPhone11,2") {
				return "iPhone XS"
			} else if strings.Contains(ua, "iPhone11,8") {
				return "iPhone XR"
			}
			return "iPhone X"
		}

		// iPhone X
		if strings.Contains(ua, "iPhone10,") {
			return "iPhone X"
		}

		// iPhone SE
		if strings.Contains(ua, "iPhone8,4") {
			return "iPhone SE"
		}
		if strings.Contains(ua, "iPhone12,8") {
			return "iPhone SE (2nd)"
		}
		if strings.Contains(ua, "iPhone14,6") {
			return "iPhone SE (3rd)"
		}

		// 通用 iPhone
		return "iPhone"
	}

	return "iOS设备"
}

// parseAndroidDevice 解析Android设备
func parseAndroidDevice(userAgent string) string {
	ua := userAgent

	// Android User-Agent 格式一般为:
	// Mozilla/5.0 (Linux; Android 13; SM-S918B Build/TP1A.220624.014) ...

	// 1. 尝试提取完整的设备型号
	// 匹配 Android 版本后面的设备型号
	re := regexp.MustCompile(`Android\s+[\d.]+;\s*([^)]+?)(?:\s+Build|;|\))`)
	matches := re.FindStringSubmatch(ua)

	if len(matches) > 1 {
		model := strings.TrimSpace(matches[1])

		// 清理一些无用的信息
		model = strings.Replace(model, "Build/", "", -1)
		model = strings.TrimSpace(model)

		if model == "" {
			return "Android设备"
		}

		// 识别主流品牌
		modelUpper := strings.ToUpper(model)

		// 华为/荣耀
		if strings.HasPrefix(modelUpper, "HUAWEI") || strings.HasPrefix(modelUpper, "HW-") {
			return parseHuaweiModel(model)
		}
		if strings.HasPrefix(modelUpper, "HONOR") || strings.HasPrefix(modelUpper, "HON-") {
			return parseHonorModel(model)
		}

		// 小米/Redmi
		if strings.HasPrefix(modelUpper, "MI ") || strings.HasPrefix(modelUpper, "XIAOMI") {
			return parseXiaomiModel(model)
		}
		if strings.HasPrefix(modelUpper, "REDMI") || strings.HasPrefix(modelUpper, "M20") {
			return parseRedmiModel(model)
		}

		// OPPO
		if strings.HasPrefix(modelUpper, "OPPO") || strings.HasPrefix(modelUpper, "CPH") ||
			strings.HasPrefix(modelUpper, "PCLM") || strings.HasPrefix(modelUpper, "PDCM") {
			return parseOppoModel(model)
		}

		// vivo
		if strings.HasPrefix(modelUpper, "VIVO") || strings.HasPrefix(modelUpper, "V20") {
			return parseVivoModel(model)
		}

		// 三星
		if strings.HasPrefix(modelUpper, "SM-") || strings.HasPrefix(modelUpper, "SAMSUNG") {
			return parseSamsungModel(model)
		}

		// 一加
		if strings.HasPrefix(modelUpper, "ONEPLUS") || strings.Contains(modelUpper, "1+") {
			return parseOnePlusModel(model)
		}

		// realme
		if strings.HasPrefix(modelUpper, "REALME") || strings.HasPrefix(modelUpper, "RMX") {
			return parseRealmeModel(model)
		}

		// Google Pixel
		if strings.Contains(modelUpper, "PIXEL") {
			return parsePixelModel(model)
		}

		// 如果型号太长，截取前20个字符
		if len(model) > 20 {
			return model[:20] + "..."
		}

		return model
	}

	return "Android设备"
}

// 华为设备解析
func parseHuaweiModel(model string) string {
	modelUpper := strings.ToUpper(model)

	// Mate 系列
	if strings.Contains(modelUpper, "MATE") {
		if strings.Contains(modelUpper, "MATE 60") {
			return "华为 Mate 60"
		} else if strings.Contains(modelUpper, "MATE 50") {
			return "华为 Mate 50"
		} else if strings.Contains(modelUpper, "MATE 40") {
			return "华为 Mate 40"
		}
		return "华为 Mate"
	}

	// P 系列
	if strings.Contains(modelUpper, " P60") {
		return "华为 P60"
	} else if strings.Contains(modelUpper, " P50") {
		return "华为 P50"
	} else if strings.Contains(modelUpper, " P40") {
		return "华为 P40"
	}

	// nova 系列
	if strings.Contains(modelUpper, "NOVA") {
		return "华为 Nova"
	}

	return "华为手机"
}

// 荣耀设备解析
func parseHonorModel(model string) string {
	modelUpper := strings.ToUpper(model)

	if strings.Contains(modelUpper, "MAGIC") {
		if strings.Contains(modelUpper, "MAGIC 6") {
			return "荣耀 Magic 6"
		} else if strings.Contains(modelUpper, "MAGIC 5") {
			return "荣耀 Magic 5"
		}
		return "荣耀 Magic"
	}

	if strings.Contains(modelUpper, "HONOR 90") {
		return "荣耀 90"
	} else if strings.Contains(modelUpper, "HONOR 80") {
		return "荣耀 80"
	}

	return "荣耀手机"
}

// 小米设备解析
func parseXiaomiModel(model string) string {
	modelUpper := strings.ToUpper(model)

	if strings.Contains(modelUpper, "MI 14") || strings.Contains(modelUpper, "XIAOMI 14") {
		return "小米 14"
	} else if strings.Contains(modelUpper, "MI 13") || strings.Contains(modelUpper, "XIAOMI 13") {
		return "小米 13"
	} else if strings.Contains(modelUpper, "MI 12") || strings.Contains(modelUpper, "XIAOMI 12") {
		return "小米 12"
	} else if strings.Contains(modelUpper, "MI 11") || strings.Contains(modelUpper, "XIAOMI 11") {
		return "小米 11"
	}

	return "小米手机"
}

// Redmi设备解析
func parseRedmiModel(model string) string {
	modelUpper := strings.ToUpper(model)

	if strings.Contains(modelUpper, "K60") {
		return "Redmi K60"
	} else if strings.Contains(modelUpper, "K50") {
		return "Redmi K50"
	} else if strings.Contains(modelUpper, "NOTE 12") {
		return "Redmi Note 12"
	} else if strings.Contains(modelUpper, "NOTE 11") {
		return "Redmi Note 11"
	}

	return "Redmi手机"
}

// OPPO设备解析
func parseOppoModel(model string) string {
	modelUpper := strings.ToUpper(model)

	if strings.Contains(modelUpper, "FIND X") {
		if strings.Contains(modelUpper, "FIND X6") {
			return "OPPO Find X6"
		} else if strings.Contains(modelUpper, "FIND X5") {
			return "OPPO Find X5"
		}
		return "OPPO Find X"
	}

	if strings.Contains(modelUpper, "RENO") {
		if strings.Contains(modelUpper, "RENO 11") {
			return "OPPO Reno 11"
		} else if strings.Contains(modelUpper, "RENO 10") {
			return "OPPO Reno 10"
		}
		return "OPPO Reno"
	}

	return "OPPO手机"
}

// vivo设备解析
func parseVivoModel(model string) string {
	modelUpper := strings.ToUpper(model)

	if strings.Contains(modelUpper, "X100") {
		return "vivo X100"
	} else if strings.Contains(modelUpper, "X90") {
		return "vivo X90"
	} else if strings.Contains(modelUpper, "X80") {
		return "vivo X80"
	}

	if strings.Contains(modelUpper, "IQOO") {
		return "iQOO手机"
	}

	return "vivo手机"
}

// 三星设备解析
func parseSamsungModel(model string) string {
	modelUpper := strings.ToUpper(model)

	// Galaxy S 系列
	if strings.Contains(modelUpper, "SM-S") {
		if strings.Contains(modelUpper, "SM-S918") || strings.Contains(modelUpper, "SM-S916") {
			return "Galaxy S23"
		} else if strings.Contains(modelUpper, "SM-S908") || strings.Contains(modelUpper, "SM-S906") {
			return "Galaxy S22"
		}
		return "Galaxy S系列"
	}

	// Galaxy Note 系列
	if strings.Contains(modelUpper, "SM-N") {
		return "Galaxy Note系列"
	}

	// Galaxy A 系列
	if strings.Contains(modelUpper, "SM-A") {
		return "Galaxy A系列"
	}

	return "三星手机"
}

// 一加设备解析
func parseOnePlusModel(model string) string {
	modelUpper := strings.ToUpper(model)

	if strings.Contains(modelUpper, "ONEPLUS 12") || strings.Contains(modelUpper, "1+ 12") {
		return "一加 12"
	} else if strings.Contains(modelUpper, "ONEPLUS 11") || strings.Contains(modelUpper, "1+ 11") {
		return "一加 11"
	} else if strings.Contains(modelUpper, "ONEPLUS 10") || strings.Contains(modelUpper, "1+ 10") {
		return "一加 10"
	}

	return "一加手机"
}

// realme设备解析
func parseRealmeModel(model string) string {
	modelUpper := strings.ToUpper(model)

	if strings.Contains(modelUpper, "GT") {
		if strings.Contains(modelUpper, "GT5") {
			return "realme GT5"
		} else if strings.Contains(modelUpper, "GT3") {
			return "realme GT3"
		}
		return "realme GT"
	}

	return "realme手机"
}

// Google Pixel设备解析
func parsePixelModel(model string) string {
	modelUpper := strings.ToUpper(model)

	if strings.Contains(modelUpper, "PIXEL 8") {
		return "Google Pixel 8"
	} else if strings.Contains(modelUpper, "PIXEL 7") {
		return "Google Pixel 7"
	} else if strings.Contains(modelUpper, "PIXEL 6") {
		return "Google Pixel 6"
	}

	return "Google Pixel"
}

// parsePCDevice 解析PC设备
func parsePCDevice(userAgent string) string {
	ua := userAgent

	// 解析浏览器信息
	browser := ""
	if strings.Contains(ua, "Edg/") || strings.Contains(ua, "Edge/") {
		browser = "Edge"
	} else if strings.Contains(ua, "Chrome/") {
		browser = "Chrome"
	} else if strings.Contains(ua, "Safari/") && !strings.Contains(ua, "Chrome") {
		browser = "Safari"
	} else if strings.Contains(ua, "Firefox/") {
		browser = "Firefox"
	} else if strings.Contains(ua, "MSIE") || strings.Contains(ua, "Trident/") {
		browser = "IE"
	} else {
		browser = "浏览器"
	}

	// 解析操作系统
	os := ""
	if strings.Contains(ua, "Windows NT 10.0") {
		os = "Windows 10"
	} else if strings.Contains(ua, "Windows NT 11.0") {
		os = "Windows 11"
	} else if strings.Contains(ua, "Windows") {
		os = "Windows"
	} else if strings.Contains(ua, "Macintosh") || strings.Contains(ua, "Mac OS X") {
		os = "Mac"
	} else if strings.Contains(ua, "Linux") {
		os = "Linux"
	}

	if os != "" {
		return fmt.Sprintf("%s · %s", browser, os)
	}

	return browser
}
