import axios, { type AxiosError, type AxiosInstance, type AxiosRequestConfig, type AxiosResponse } from "axios";
import { message } from "antd";
import { checkStatus, ResultEnum } from "./helper";
import type { AuthResult, Result, ResultData } from "@/types";
import { useAuthStore } from "@/stores";
import authService from "./service/authService";
import { getLocale, t } from "@/i18n/runtime";

declare module "axios" {
  export interface AxiosRequestConfig {
    /** 不弹全局错误提示，由调用方自己处理失败 */
    _silent?: boolean;
    /** 已经因为登录态过期重放过一次 */
    _retry?: boolean;
  }
}

// 登录、刷新令牌这两个接口返回 401 是在说「账号或令牌不对」，不是登录态过期，不走自动刷新。
const AUTH_PATHS = ["/auth/login", "/auth/refresh"];

const buildAuth = (token: string) => {
  const type = useAuthStore.getState().tokenType;
  return `${type || "Bearer"} ${token}`;
};

const gotoLogin = () => {
  if (location.pathname === "/login") return;
  const back = encodeURIComponent(location.pathname + location.search);
  location.href = `/login?redirect=${back}`;
};

// 没有刷新令牌可用时，伪装成一个 401，让上层按「登录已失效」处理
const sessionLost = () => Object.assign(new Error(t("登录已失效")), { response: { status: 401 } });

class RequestHttp {
  service: AxiosInstance;
  private refreshing: Promise<AuthResult> | null = null;

  constructor(cfg: AxiosRequestConfig) {
    this.service = axios.create(cfg);

    this.service.interceptors.request.use((config) => {
      const token = useAuthStore.getState().accessToken;
      config.headers.Authorization = token ? buildAuth(token) : "";
      // 服务端按这个头决定提示语用哪种语言（登录失败原因、参数校验……），和界面语言保持一致
      config.headers["X-Lang"] = getLocale();
      return config;
    });

    this.service.interceptors.response.use(
      (response: AxiosResponse) => (response.config.responseType === "blob" ? response : response.data),
      (error: AxiosError<Result>) => {
        if (axios.isCancel(error)) return Promise.resolve(null);
        const { response, config } = error;
        const status = response?.status;
        const isAuthPath = AUTH_PATHS.some((p) => config?.url?.includes(p));

        // 访问令牌过期：用刷新令牌换一对新的，再重放原请求。同时碰到 401 的请求共用同一次刷新。
        if (status === 401 && config && !config._retry && !isAuthPath) {
          return this.refresh()
            .then((auth) => {
              config._retry = true;
              config.headers.Authorization = buildAuth(auth.accessToken);
              return this.service(config);
            })
            .catch((e: AxiosError) => {
              const s = e?.response?.status;
              if (s === 401 || s === 403) {
                // 刷新令牌也不认了：登录态确实没了
                useAuthStore.getState().setLogout();
                message.error(t("登录已过期，请重新登录"));
                gotoLogin();
              } else if (!config._silent) {
                // 服务不可达或出错：登录态还在，不清
                message.error(t("网络异常，请稍后重试"));
              }
              return Promise.reject(e);
            });
        }

        // 首次登录或被重置密码后，除了改密码以外的接口一律 403，直接送去改密码
        if (status === 403 && useAuthStore.getState().user?.mustChangePwd && location.pathname !== "/change-password") {
          location.href = "/change-password?forced=1";
          return Promise.reject(error);
        }

        if (status === 401 && !isAuthPath) {
          useAuthStore.getState().setLogout();
          gotoLogin();
          return Promise.reject(error);
        }

        if (config?._silent) return Promise.reject(error);

        const data = response?.data;
        if (data?.msg) message.error(data.msg);
        else if (status) checkStatus(status);
        return Promise.reject(error);
      },
    );
  }

  // 用刷新令牌换新会话。并发的调用拿到的是同一个 Promise；结束后清掉，下次再从头来。
  private refresh(): Promise<AuthResult> {
    if (!this.refreshing) {
      const refreshToken = useAuthStore.getState().refreshToken;
      const p = refreshToken
        ? authService.refresh({ refreshToken }, true).then((res) => {
            if (res?.code !== ResultEnum.SUCCESS || !res.data?.accessToken) {
              throw sessionLost();
            }
            useAuthStore.getState().setSession(res.data);
            return res.data;
          })
        : Promise.reject(sessionLost());
      this.refreshing = p;
      p.catch(() => {})
        .finally(() => {
          if (this.refreshing === p) this.refreshing = null;
        })
        // 刷新成功时 p 正常结束；这里兜住 finally 链上可能出现的异常
        .catch(() => {});
    }
    return this.refreshing;
  }

  get<T = unknown>(url: string, params?: object, options: AxiosRequestConfig = {}): Promise<ResultData<T>> {
    return this.service.get(url, { params, ...options });
  }

  post<T = unknown>(url: string, data?: object, options: AxiosRequestConfig = {}): Promise<ResultData<T>> {
    return this.service.post(url, data, options);
  }

  put<T = unknown>(url: string, data?: object, options: AxiosRequestConfig = {}): Promise<ResultData<T>> {
    return this.service.put(url, data, options);
  }

  /** params 作为查询参数发送（后端的 DELETE 接口从 query 里取参数） */
  delete<T = unknown>(url: string, params?: object, options: AxiosRequestConfig = {}): Promise<ResultData<T>> {
    return this.service.delete(url, { params, ...options });
  }

  /** 表单上传。不设超时，进度通过 onProgress 回调 */
  upload<T = unknown>(url: string, formData: FormData, onProgress?: (sent: number) => void): Promise<ResultData<T>> {
    return this.service.post(url, formData, {
      headers: { "Content-Type": "multipart/form-data" },
      timeout: 0,
      _silent: true,
      onUploadProgress: (e) => onProgress?.(e.loaded),
    });
  }

  /** 直接 PUT 一块二进制（分片上传用），失败不弹全局提示 */
  putBlob<T = unknown>(url: string, blob: Blob, onProgress?: (sent: number) => void): Promise<ResultData<T>> {
    return this.service.put(url, blob, {
      headers: { "Content-Type": "application/octet-stream" },
      timeout: 0,
      _silent: true,
      onUploadProgress: (e) => onProgress?.(e.loaded),
    });
  }
}

export default new RequestHttp({ baseURL: "/api/v1", timeout: ResultEnum.TIMEOUT as number });
