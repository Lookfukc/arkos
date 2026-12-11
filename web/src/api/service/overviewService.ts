import http from "../index";
import type { Overview } from "@/types";

const overviewService = {
  /** 概览：桶数、对象数、数据盘用量、版本、运行时长 */
  get() {
    return http.get<Overview>("/overview", undefined, { _silent: true });
  },
};

export default overviewService;
