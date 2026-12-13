import axios from "axios";
import type { AxiosRequestConfig, Canceler } from "axios";
import { message as antdMessage } from "antd";
import { t } from "@/i18n/runtime";

const pendingMap = new Map<string, Canceler>();

const getPendingUrl = (config: AxiosRequestConfig) =>
  [config.method, config.url, JSON.stringify(config.params), JSON.stringify(config.data)].join("&");

export class AxiosCanceler {
  addPending(config: AxiosRequestConfig) {
    this.removePending(config);
    const url = getPendingUrl(config);
    config.cancelToken = new axios.CancelToken((cancel) => {
      if (!pendingMap.has(url)) pendingMap.set(url, cancel);
    });
  }

  removePending(config: AxiosRequestConfig) {
    const url = getPendingUrl(config);
    if (pendingMap.has(url)) {
      const cancel = pendingMap.get(url);
      cancel && cancel();
      pendingMap.delete(url);
    }
  }

  removeAllPending() {
    pendingMap.forEach((cancel) => cancel && cancel());
    pendingMap.clear();
  }
}

export const checkStatus = (status: number | string): void => {
  let msg = "";
  switch (String(status)) {
    case "401": msg = t("登录信息已过期 请重新登录"); break;
    case "403": msg = t("当前账号无权限访问"); break;
    case "404": msg = t("访问的资源不存在"); break;
    case "408": msg = t("请求超时 请稍后重试"); break;
    case "500": msg = t("服务异常"); break;
    case "502": msg = t("网关错误"); break;
    case "503": msg = t("服务不可用"); break;
    case "504": msg = t("网关超时"); break;
    default: msg = t("操作过于频繁");
  }
  antdMessage.error(msg);
};

export const ResultEnum = {
  SUCCESS: 200,
  ERROR: 1,
  UNAUTHORIZED: 401,
  TIMEOUT: 60000,
};
