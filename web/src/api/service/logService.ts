import http from "../index";
import type { LoginLog, OpLog, PageData, ReqPage } from "@/types";

const logService = {
  /** 登录记录（成功和失败都有） */
  logins(params: ReqPage) {
    return http.get<PageData<LoginLog>>("/logs/logins", params);
  },
  /** 管理操作记录 */
  ops(params: ReqPage) {
    return http.get<PageData<OpLog>>("/logs/ops", params);
  },
};

export default logService;
