import http from "@/api";

/** 趋势里的一格：一小时或一天 */
export interface ReportPoint {
  /** RFC3339，这一格的起点 */
  time: string;
  /** 横轴上显示的文字，按小时是「01-02 15:00」，按天是「01-02」 */
  label: string;
  ingressBytes: number;
  egressBytes: number;
  requests: number;
}

export interface ReportBucket {
  name: string;
  requests: number;
  ingressBytes: number;
  egressBytes: number;
  objects: number;
  size: number;
  /** 只统计了查看者有权限看到的那部分对象 */
  partial: boolean;
}

export interface ReportOp {
  /** S3 操作名，如 GetObject、PutObject */
  op: string;
  requests: number;
  ingressBytes: number;
  egressBytes: number;
}

/** 有登录的一天 */
export interface ReportLogin {
  /** YYYY-MM-DD */
  day: string;
  total: number;
  failed: number;
}

export interface ReportAction {
  /** 管理口的操作代码 */
  action: string;
  count: number;
}

export interface Report {
  from: string;
  to: string;
  /** 范围不超过 48 小时是 hour，否则是 day */
  step: "hour" | "day";
  /** 从 from 到 to 每一格都有，没有流量的格子是 0 */
  series: ReportPoint[];
  totals: {
    ingressBytes: number;
    egressBytes: number;
    requests: number;
    logins: number;
    loginFailed: number;
  };
  /** 请求最多的一格；这段时间没有请求时是 null */
  peak: ReportPoint | null;
  /** 按请求数从多到少；已经删掉但有过流量的桶也在 */
  buckets: ReportBucket[];
  /** 按请求数从多到少 */
  ops: ReportOp[];
  /** 有登录的日子，按日期升序 */
  logins: ReportLogin[];
  /** 管理口的操作，按次数从多到少 */
  actions: ReportAction[];
}

const reportService = {
  /** 取一段时间的报表。from、to 是 YYYY-MM-DD，两头都含；都省略就是今天。最长 366 天。 */
  get: (from?: string, to?: string) => http.get<Report>("/reports", { from, to }),
};

export default reportService;
