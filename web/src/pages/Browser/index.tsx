import {useCallback, useEffect, useMemo, useRef, useState} from "react";
import {useNavigate, useParams, useSearchParams} from "react-router-dom";
import {
    AudioOutlined,
    CloudUploadOutlined,
    CopyOutlined,
    DeleteOutlined,
    EyeOutlined,
    FileAddOutlined,
    FileExcelOutlined,
    FileImageOutlined,
    FileMarkdownOutlined,
    FileOutlined,
    FilePdfOutlined,
    FilePptOutlined,
    FileTextOutlined,
    FileWordOutlined,
    FileZipOutlined,
    FolderAddOutlined,
    FolderOpenOutlined,
    FolderOutlined,
    LinkOutlined,
    ReloadOutlined,
    SearchOutlined,
    StopOutlined,
    VideoCameraOutlined,
} from "@ant-design/icons";
import {
    Breadcrumb,
    Button,
    Checkbox,
    Dropdown,
    Form,
    Input,
    message,
    Modal,
    Select,
    Space,
    Table,
    type TableProps,
    Tag,
    Tooltip,
    Typography,
} from "antd";
import bucketService from "@/api/service/bucketService";
import objectService from "@/api/service/objectService";
import overviewService from "@/api/service/overviewService";
import Preview from "@/components/Preview";
import {useAuthStore} from "@/stores";
import type {Bucket, ObjectPage, StoreObject} from "@/types";
import {enqueue, UPLOADED_EVENT} from "@/utils/uploader";
import {collectDropped, type DroppedFile} from "@/utils/drop";
import {copyText, isPreviewable} from "@/utils";
import {formatSize} from "@/utils/formatSize";
import {canWriteAnywhere, canWriteAt, canWriteBucket, restricted, restrictionLabel, restrictionsOf, writablePrefixes} from "@/utils/perm";
import {formatTime} from "@/utils/time";
import "../console.scss";
import { useI18n } from "@/contexts/I18nContext";
import { t as tr } from "@/i18n/runtime";

// 一页取多少条；取不完时下面出现「加载更多」
const PAGE = 300;
// 分享链接的有效期（秒）
// 有效期的文字随语言变，所以每次现取
const expiryOptions = () => [
    {value: 3600, label: tr("链接 1 小时内有效")},
    {value: 3600 * 24, label: tr("链接 1 天内有效")},
    {value: 3600 * 24 * 7, label: tr("链接 7 天内有效")},
];

const isDir = (key: string) => key.endsWith("/");

function renderFileIcon(contentType: string, key: string): React.ReactNode {
    const ct = (contentType || "").toLowerCase();
    const ext = (key.split(".").pop() || "").toLowerCase();
    if (ct.startsWith("image/") || /^(png|jpe?g|gif|webp|svg|bmp|ico|avif)$/.test(ext)) {
        return <FileImageOutlined className="obj-icon" style={{color: "#38bdf8"}}/>;
    }
    if (ct === "application/pdf" || ext === "pdf") {
        return <FilePdfOutlined className="obj-icon" style={{color: "#ef4444"}}/>;
    }
    if (ct.includes("wordprocessingml") || ext === "doc" || ext === "docx") {
        return <FileWordOutlined className="obj-icon" style={{color: "#2563eb"}}/>;
    }
    if (ct.includes("spreadsheetml") || ct === "application/vnd.ms-excel" || /^(xlsx|xls|csv)$/.test(ext)) {
        return <FileExcelOutlined className="obj-icon" style={{color: "#16a34a"}}/>;
    }
    if (ct.includes("presentationml") || ct === "application/vnd.ms-powerpoint" || ext === "ppt" || ext === "pptx") {
        return <FilePptOutlined className="obj-icon" style={{color: "#ea580c"}}/>;
    }
    if (ct === "text/markdown" || ext === "md" || ext === "markdown") {
        return <FileMarkdownOutlined className="obj-icon" style={{color: "#a855f7"}}/>;
    }
    if (ct.startsWith("video/") || /^(mp4|webm|mov|mkv|avi|flv)$/.test(ext)) {
        return <VideoCameraOutlined className="obj-icon" style={{color: "#6366f1"}}/>;
    }
    if (ct.startsWith("audio/") || /^(mp3|wav|ogg|flac|aac|m4a)$/.test(ext)) {
        return <AudioOutlined className="obj-icon" style={{color: "#ec4899"}}/>;
    }
    if (/^(zip|tar|gz|tgz|rar|7z|bz2|xz)$/.test(ext) || ct.includes("zip") || ct.includes("compressed")) {
        return <FileZipOutlined className="obj-icon" style={{color: "#d97706"}}/>;
    }
    if (ct.startsWith("text/") || ct.includes("json") || ct.includes("xml") || /^(txt|json|xml|yaml|yml|log|ini|conf|ts|tsx|js|jsx|go|py|java|sh|sql|css|html)$/.test(ext)) {
        return <FileTextOutlined className="obj-icon" style={{color: "#64748b"}}/>;
    }
    return <FileOutlined className="obj-icon obj-icon-file"/>;
}

// 表格里的一行：文件是完整的对象；文件夹来自 prefixes，只有一个带结尾 / 的 key
type Row = Pick<StoreObject, "key" | "size" | "contentType" | "lastModified"> & { dir: boolean };

// 文件夹排在前面，和常见文件管理器的习惯一致
// 当前目录自己的占位对象（key 就等于当前前缀，比如 docs/ 里的 docs/）不算一项，否则进文件夹会多出一行空名字
const toRows = (page: ObjectPage, prefix: string): Row[] => [
    ...(page.prefixes ?? []).map((key): Row => ({key, dir: true, size: 0, contentType: "", lastModified: ""})),
    ...(page.objects ?? [])
        .filter((o) => o.key !== prefix)
        .map((o): Row => ({...o, dir: false})),
];

function safeDecode(value: string): string {
    try {
        return decodeURIComponent(value);
    } catch {
        return value;
    }
}

const Browser: React.FC = () => {
    const { t } = useI18n();
    const {name = ""} = useParams();
    const bucket = safeDecode(name);
    const navigate = useNavigate();
    const [params, setParams] = useSearchParams();
    const prefix = params.get("prefix") ?? "";
    const [messageApi, contextHolder] = message.useMessage();
    // 当前目录能不能写：上传、新建文件夹、删除选中、拖拽上传都看它
    // 授权可能只覆盖桶里的某一段路径，所以按当前目录判，不按整个桶判
    const me = useAuthStore((s) => s.user);
    const writable = canWriteAt(me, bucket, prefix);
    // 当前目录只读时，桶里还有没有别的地方能写：有就在提示里把位置告诉人家
    const writableList = useMemo(() => (writable ? [] : writablePrefixes(me, bucket)), [me, bucket, writable]);
    // 「复制」要把文件写进另一个位置，一处能写的都没有就不给这个按钮
    const copyable = canWriteAnywhere(me);
    // 用户组关掉的操作：有读写授权也不给按钮（口径同后端，接口那头也会拒绝）
    const canUpload = writable && !restricted(me, "upload");
    const canMkdir = writable && !restricted(me, "mkdir");
    const canDelete = writable && !restricted(me, "delete");
    const canShare = !restricted(me, "share");
    const canUploadLink = !restricted(me, "upload_link");
    const canCopy = copyable && !restricted(me, "copy");
    // 移动 = 复制过去 + 删掉原文件，删不了就不能移动
    const canMove = !restricted(me, "delete");
    // 被关掉的操作的名字，工具栏上提示用。就六项，名字又随语言变，不用缓存
    const restrictedNames = restrictionsOf(me).map((r) => restrictionLabel(r));

    const [info, setInfo] = useState<Bucket | null>(null);
    const [s3Endpoint, setS3Endpoint] = useState("");
    const [rows, setRows] = useState<Row[]>([]);
    // 「加载更多」接在后面的那部分
    const [extra, setExtra] = useState<Row[]>([]);
    const [truncated, setTruncated] = useState(false);
    const [nextToken, setNextToken] = useState("");
    const [loading, setLoading] = useState(false);
    const [selected, setSelected] = useState<string[]>([]);
    const [searchInput, setSearchInput] = useState("");
    const [search, setSearch] = useState("");
    const [dropOver, setDropOver] = useState(false);
    const [preview, setPreview] = useState<(StoreObject & { url: string }) | null>(null);
    const [expiry, setExpiry] = useState<number>(() => {
        try {
            const saved = Number(localStorage.getItem("arkos.presignExpiry"));
            if (expiryOptions().some((o) => o.value === saved)) return saved;
        } catch {
            // 忽略隐私模式下 localStorage 不可用
        }
        return 3600 * 24;
    });
    const changeExpiry = (val: number) => {
        setExpiry(val);
        try {
            localStorage.setItem("arkos.presignExpiry", String(val));
        } catch {
            // 忽略写入失败
        }
    };

    const fileRef = useRef<HTMLInputElement>(null);
    const dirRef = useRef<HTMLInputElement>(null);

    // 新建文件夹
    const [folderOpen, setFolderOpen] = useState(false);
    const [folderName, setFolderName] = useState("");

    // 复制 / 移动
    const [copyOpen, setCopyOpen] = useState(false);
    const [copySource, setCopySource] = useState<Row | null>(null);
    const [allBuckets, setAllBuckets] = useState<string[]>([]);
    const [copyForm] = Form.useForm<{ targetBucket: string; targetKey: string; move: boolean }>();

    // 搜索框停顿一下再查，别每敲一个字就发一次请求
    useEffect(() => {
        const timer = window.setTimeout(() => setSearch(searchInput.trim()), 300);
        return () => window.clearTimeout(timer);
    }, [searchInput]);

    // mode=auto：换了目录或刷新，整个列表替换；mode=more：接着上次的位置往下取
    const fetchList = useCallback(
        async (opts: { mode?: "auto" | "more"; token?: string } = {}) => {
            const {mode = "auto"} = opts;
            if (!bucket) return;
            setLoading(true);
            try {
                const res = await objectService.list(bucket, {
                    prefix: prefix + search,
                    // 搜索时要把子目录里的文件也找出来，所以不按目录折叠
                    delimiter: search ? "" : "/",
                    limit: PAGE,
                    token: mode === "more" ? opts.token : undefined,
                });
                if (res?.code !== 200 || !res.data) {
                    if (res) messageApi.error(res.msg || t("读取文件列表失败"));
                    return;
                }
                setTruncated(!!res.data.truncated);
                setNextToken(res.data.nextToken ?? "");
                if (mode === "more") {
                    setExtra((prev) => [...prev, ...toRows(res.data!, prefix)]);
                } else {
                    setRows(toRows(res.data!, prefix));
                    setExtra([]);
                    setSelected([]);
                }
            } finally {
                setLoading(false);
            }
        },
        [bucket, prefix, search, messageApi, t],
    );

    // 换桶、换目录、改搜索词都重新读
    useEffect(() => {
        void fetchList();
    }, [fetchList]);

    useEffect(() => {
        overviewService.get().then((res) => {
            if (res?.code === 200 && res.data?.s3Endpoint) setS3Endpoint(res.data.s3Endpoint);
        });
    }, []);

    useEffect(() => {
        if (!bucket) return;
        bucketService.detail(bucket).then((res) => {
            if (res?.code === 200 && res.data) setInfo(res.data);
            else if (res) navigate("/buckets", {replace: true});
        });
    }, [bucket, navigate]);

    // 上传面板里传完一个文件，就刷新一下它所在的目录
    useEffect(() => {
        const onUploaded = (e: Event) => {
            const detail = (e as CustomEvent<{ bucket: string; prefix: string }>).detail;
            if (detail?.bucket === bucket && (detail.prefix || "").startsWith(prefix)) void fetchList();
        };
        window.addEventListener(UPLOADED_EVENT, onUploaded);
        return () => window.removeEventListener(UPLOADED_EVENT, onUploaded);
    }, [bucket, prefix, fetchList]);

    const go = (next: string) => setParams(next ? {prefix: next} : {});
    const reload = () => void fetchList();

    const crumbs = useMemo(() => {
        const parts = prefix.split("/").filter(Boolean);
        return parts.map((label, i) => ({label, path: parts.slice(0, i + 1).join("/") + "/"}));
    }, [prefix]);

    // ===== 上传 =====
    const startUpload = (files: DroppedFile[]) => {
        if (enqueue(bucket, prefix, files)) {
            messageApi.info(t("开始上传 {p1} 个文件", { p1: files.length }));
        }
    };

    const onPicked = (list: FileList | null, fromFolder: boolean) => {
        const input = (fromFolder ? dirRef : fileRef).current;
        // 先把文件拷出来，再清空选择框：list 和 input.files 是同一个对象，清空之后它就空了。
        const files = list
            ? Array.from(list).map((file) => ({
                file,
                key: prefix + (fromFolder && file.webkitRelativePath ? file.webkitRelativePath : file.name),
            }))
            : [];
        if (input) input.value = "";
        if (files.length) startUpload(files);
    };

    const onDrop = async (e: React.DragEvent) => {
        e.preventDefault();
        setDropOver(false);
        // 必须在 drop 事件里同步把 items 交出去：事件一结束，DataTransferItemList 就失效了
        const files = await collectDropped(e.dataTransfer.items, prefix);
        startUpload(files);
    };

    // ===== 删除 =====
    const remove = async (keys: string[], what: string) => {
        const res = await objectService.removeMany(bucket, keys, true);
        if (res?.code === 200) {
            messageApi.success(t("{what}已删除", { what: what }));
            reload();
        } else if (res) {
            messageApi.error(res.msg || t("删除失败"));
        }
    };

    const confirmRemove = (keys: string[], what: string) => {
        const hasFolder = keys.some(isDir);
        Modal.confirm({
            title: t("删除{what}", { what: what }),
            content: t("{p1}删除后找不回来，确定吗？", { p1: hasFolder ? t("选中的文件夹会连同里面的内容一起删除，") : "" }),
            okText: t("common.delete"),
            okButtonProps: {danger: true},
            cancelText: t("common.cancel"),
            onOk: () => remove(keys, what),
        });
    };

    // ===== 下载与预览 =====
    const openObject = async (obj: Row, inline: boolean) => {
        const res = await objectService.ticket(bucket, obj.key);
        if (res?.code !== 200 || !res.data) {
            messageApi.error(res?.msg || t("拿不到下载凭证"));
            return;
        }
        const url = objectService.downloadURL(bucket, obj.key, res.data.ticket, inline);
        if (inline) {
            setPreview({
                bucket,
                key: obj.key,
                size: obj.size,
                etag: "",
                contentType: obj.contentType,
                lastModified: obj.lastModified,
                url
            });
            return;
        }
        const a = document.createElement("a");
        a.href = url;
        a.download = obj.key.split("/").pop() || obj.key;
        a.click();
    };

    // 点文件名：能预览的就地预览，不能的直接下载
    const clickObject = (obj: Row) => void openObject(obj, isPreviewable(obj.contentType || "", obj.key));

    // ===== 分享链接 =====
    const share = async (obj: Row, kind: "PUBLIC" | "VIEW" | "DOWNLOAD" | "PUT") => {
        let url = "";
        if (kind === "PUBLIC") {
            const base = (s3Endpoint || `${window.location.protocol}//${window.location.hostname}:9000`).replace(/\/+$/, "");
            const encodedKey = obj.key.split("/").map(encodeURIComponent).join("/");
            url = `${base}/${encodeURIComponent(bucket)}/${encodedKey}`;
        } else {
            const method = kind === "PUT" ? "PUT" : "GET";
            const disposition = kind === "VIEW" ? "inline" : kind === "DOWNLOAD" ? "attachment" : undefined;
            const res = await objectService.presign(bucket, obj.key, method, expiry, disposition);
            if (res?.code !== 200 || !res.data) {
                messageApi.error(res?.msg || t("生成链接失败"));
                return;
            }
            url = res.data.url;
        }
        const copied = await copyText(url);
        if (copied) {
            messageApi.success(
                kind === "PUBLIC"
                    ? t("公开直链已复制（永久有效，无需签名）")
                    : kind === "VIEW"
                        ? t("浏览链接已复制（浏览器打开可直接查看）")
                        : t("链接已复制，到期之前谁拿到都能用"),
            );
        } else {
            Modal.info({
                title: t("链接没能自动复制"),
                content: <Typography.Paragraph className="mono">{url}</Typography.Paragraph>
            });
        }
    };

    // ===== 复制 / 移动 =====
    const openCopy = async (obj: Row) => {
        let names = allBuckets;
        if (!names.length) {
            const res = await bucketService.list();
            if (res?.code === 200 && Array.isArray(res.data)) {
                names = res.data.map((b) => b.name);
                setAllBuckets(names);
            }
        }
        // 目标桶只列能写的。默认挑一个「按原路径放过去也写得进」的桶，免得一打开就是个没权限的目标
        const targets = names.filter((b) => canWriteBucket(me, b));
        const targetBucket = canWriteAt(me, bucket, obj.key)
            ? bucket
            : targets.find((b) => canWriteAt(me, b, obj.key)) ?? targets[0] ?? bucket;
        // 哪个桶按原路径都写不进时，把目标路径落到这个桶的第一处可写位置下面（只给 2026/ 的权限就落到 2026/ 里）
        let targetKey: string = obj.key;
        if (!canWriteAt(me, targetBucket, targetKey)) {
            const place = writablePrefixes(me, targetBucket)[0];
            if (place !== undefined) targetKey = place + (obj.key.split("/").pop() || obj.key);
        }
        setCopySource(obj);
        copyForm.setFieldsValue({targetBucket, targetKey, move: false});
        setCopyOpen(true);
    };

    const doCopy = async (values: { targetBucket: string; targetKey: string; move: boolean }) => {
        if (!copySource) return;
        const targetKey = values.targetKey.trim();
        // 后端也会判；这里先拦一道，省得填了半天点下去才报 403
        if (!canWriteAt(me, values.targetBucket, targetKey)) {
            messageApi.error(t("你对目标位置没有写入权限"));
            return;
        }
        if (values.move && !canWriteAt(me, bucket, copySource.key)) {
            messageApi.error(t("你对原文件没有写入权限，不能移动"));
            return;
        }
        const res = await objectService.copy(bucket, {
            sourceKey: copySource.key,
            targetBucket: values.targetBucket,
            targetKey,
        });
        if (res?.code !== 200) {
            messageApi.error(res?.msg || t("复制失败"));
            return;
        }
        if (values.move) {
            // 复制已经成了，删除这一步失败要单独说清楚，不能报一句「已移动」把人糊弄过去
            const rm = await objectService.remove(bucket, copySource.key);
            if (rm?.code !== 200) {
                messageApi.error(t("已复制到新位置，但原文件没有删掉：{p1}", { p1: rm?.msg || t("删除失败") }));
                setCopyOpen(false);
                reload();
                return;
            }
        }
        messageApi.success(values.move ? t("已移动") : t("已复制"));
        setCopyOpen(false);
        reload();
    };

    // ===== 新建文件夹 =====
    const createFolder = async () => {
        const name = folderName.trim();
        if (!name || name.includes("/")) {
            messageApi.error(t("文件夹名不能为空，也不能含有 /"));
            return;
        }
        const res = await objectService.createFolder(bucket, prefix + name);
        if (res?.code === 200) {
            messageApi.success(t("文件夹已创建"));
            setFolderOpen(false);
            setFolderName("");
            reload();
        } else if (res) {
            messageApi.error(res.msg || t("创建失败"));
        }
    };

    const list = useMemo(() => [...rows, ...extra], [rows, extra]);
    // 原文件能不能删。只有能删的时候才给「移动」（移动 = 复制过去 + 删掉原文件）
    const sourceWritable = !!copySource && canWriteAt(me, bucket, copySource.key);
    // 复制弹窗里的目标桶：只列这个账号写得进的
    const copyTargets = useMemo(() => allBuckets.filter((b) => canWriteBucket(me, b)), [allBuckets, me]);

    const columns: TableProps<Row>["columns"] = [
        {
            title: t("common.name"),
            key: "name",
            render: (_: unknown, row) => {
                // 搜索结果里没有文件夹这一层，显示从当前目录算起的完整路径
                const label = row.key.slice(prefix.length);
                if (row.dir) {
                    return (
                        <span className="obj-name" onClick={() => go(row.key)}>
              <FolderOutlined className="obj-icon"/>
              <span>{label.replace(/\/$/, "")}</span>
            </span>
                    );
                }
                return (
                    <span className="obj-name" onClick={() => clickObject(row)}>
            {renderFileIcon(row.contentType || "", row.key)}
                        <span className={search ? "mono" : undefined}>{label}</span>
          </span>
                );
            },
        },
        {
            title: t("大小"),
            dataIndex: "size",
            width: 110,
            align: "right",
            render: (size: number, row) => (row.dir ? "" : formatSize(size)),
        },
        {
            title: t("类型"),
            dataIndex: "contentType",
            width: 170,
            ellipsis: true,
            render: (contentType: string, row) => (row.dir ? "" : contentType ? <Tag>{contentType}</Tag> : "—"),
        },
        {
            title: t("修改时间"),
            dataIndex: "lastModified",
            width: 170,
            render: (v: string, row) => (row.dir ? "" : formatTime(v)),
        },
        {
            title: t("common.actions"),
            key: "actions",
            // 五个文字按钮（预览 下载 链接 复制 删除）连图标大约 292px，给少了最后一个会被裁掉
            width: 310,
            render: (_: unknown, row) => {
                // 每一行按自己的路径判：授权只覆盖某一段时，列表里会有「看得见但删不得」的行
                const rowWritable = canWriteAt(me, bucket, row.key);
                const rowDeletable = rowWritable && canDelete;
                return row.dir ? (
                    rowDeletable ? (
                        <Button type="link" size="small" danger icon={<DeleteOutlined/>}
                                onClick={() => confirmRemove([row.key], t("文件夹"))}>
                            {t("common.delete")}</Button>
                    ) : null
                ) : (
                    <Space size={0}>
                        {isPreviewable(row.contentType || "", row.key) && (
                            <Button type="link" size="small" onClick={() => void openObject(row, true)}>
                                {t("预览")}</Button>
                        )}
                        <Button type="link" size="small" onClick={() => void openObject(row, false)}>
                            {t("下载")}</Button>
                        {/* 链接菜单里的几样各看各的用户组限制：公开直链、浏览、下载算分享链接，上传链接单算；
                            一样都不剩就不放这个菜单 */}
                        {(canShare || (rowWritable && canUploadLink)) && (
                            <Dropdown
                                trigger={["click"]}
                                menu={{
                                    items: [
                                        ...(canShare && info?.publicRead ? [{
                                            key: "PUBLIC",
                                            label: t("公开直链（永久有效，可直接当外链）")
                                        }] : []),
                                        ...(canShare ? [
                                            {key: "VIEW", label: t("浏览链接（浏览器直接打开看图/PDF）")},
                                            {key: "DOWNLOAD", label: t("下载链接（强制下载文件）")},
                                        ] : []),
                                        // 上传链接等于把这个文件的写入权限送出去，自己写不了的文件不能发
                                        ...(rowWritable && canUploadLink ? [{key: "PUT", label: t("上传链接（谁拿到都能覆盖这个文件）")}] : []),
                                    ],
                                    onClick: ({key}) => void share(row, key as "PUBLIC" | "VIEW" | "DOWNLOAD" | "PUT"),
                                }}
                            >
                                <Button type="link" size="small" icon={<LinkOutlined/>}>
                                    {t("链接")}</Button>
                            </Dropdown>
                        )}
                        {canCopy && (
                            <Button type="link" size="small" icon={<CopyOutlined/>} onClick={() => void openCopy(row)}>
                                {t("复制")}</Button>
                        )}
                        {rowDeletable && (
                            <Button type="link" size="small" danger icon={<DeleteOutlined/>}
                                    onClick={() => confirmRemove([row.key], t("文件"))}>
                                {t("common.delete")}</Button>
                        )}
                    </Space>
                );
            },
        },
    ];

    if (!bucket) return null;

    // 当前列出的条数；条数太多被截断时带个加号
    const countText = `${list.length}${truncated ? "+" : ""}`;

    // 用户组关掉了什么，工具栏上说一声，免得有人纳闷按钮去哪了
    const restrictedNote =
        restrictedNames.length > 0 ? (
            <Tooltip title={t("你所在的用户组关掉了这些操作，需要的话找管理员")}>
                <Tag icon={<StopOutlined/>} color="warning" className="browser-restrict-tag">
                    {t("用户组限制：{p1}", { p1: restrictedNames.join("、") })}
                </Tag>
            </Tooltip>
        ) : null;

    return (
        <div
            onDragOver={canUpload ? (e) => {
                e.preventDefault();
                setDropOver(true);
            } : undefined}
            onDragLeave={canUpload ? (e) => {
                // 拖到子元素上也会触发 dragleave，只有真的拖出整个页面才收起提示
                if (e.currentTarget.contains(e.relatedTarget as Node)) return;
                setDropOver(false);
            } : undefined}
            onDrop={canUpload ? (e) => void onDrop(e) : undefined}
        >
            {contextHolder}
            <div className="page-head">
                <div className="browser-title">
                    <h2>
                        <FolderOpenOutlined/> {bucket}
                    </h2>
                    {info?.publicRead && (
                        <span className="browser-public-tip">
                            <Tag color="blue" style={{ marginInlineEnd: 0 }}>{t("common.publicRead")}</Tag>
                            <span>{t("这个桶里的文件不签名也能下载，别放不想公开的东西")}</span>
                        </span>
                    )}
                </div>
                <Space wrap>
                    {/* 有效期只跟链接有关：分享链接和上传链接都被用户组关掉时，这个选择框也就没有用处了 */}
                    {(canShare || canUploadLink) && (
                        <Select
                            value={expiry}
                            options={expiryOptions()}
                            onChange={changeExpiry}
                            title={t("预签名下载链接有效期")}
                        />
                    )}
                    <Button icon={<ReloadOutlined/>} onClick={reload} loading={loading}>
                        {t("common.refresh")}</Button>
                </Space>
            </div>

            {writable ? (
                <>
                    <div className="toolbar">
                        {canUpload && (
                            <>
                                <Button type="primary" icon={<CloudUploadOutlined/>} onClick={() => fileRef.current?.click()}>
                                    {t("上传文件")}</Button>
                                <Button icon={<CloudUploadOutlined/>} onClick={() => dirRef.current?.click()}>
                                    {t("上传文件夹")}</Button>
                            </>
                        )}
                        {canMkdir && (
                            <Button icon={<FolderAddOutlined/>} onClick={() => setFolderOpen(true)}>
                                {t("新建文件夹")}</Button>
                        )}
                        {canDelete && (
                            <Button danger disabled={!selected.length} icon={<DeleteOutlined/>}
                                    onClick={() => confirmRemove(selected, t("选中的项"))}>
                                {t("删除选中{p1}", { p1: selected.length ? `(${selected.length})` : "" })}</Button>
                        )}
                        {restrictedNote}
                        <div className="toolbar-spacer"/>
                        <Input
                            allowClear
                            prefix={<SearchOutlined/>}
                            placeholder={t("按前缀搜索")}
                            value={searchInput}
                            onChange={(e) => setSearchInput(e.target.value)}
                            style={{width: 260}}
                        />
                        {canUpload && (
                            <>
                                <input ref={fileRef} type="file" multiple hidden onChange={(e) => onPicked(e.target.files, false)}/>
                                <input
                                    ref={(el) => {
                                        dirRef.current = el;
                                        // React 的类型里没有 webkitdirectory 这个属性，只能直接设在元素上（选整个文件夹用）
                                        if (el) el.setAttribute("webkitdirectory", "");
                                    }}
                                    type="file"
                                    multiple
                                    hidden
                                    onChange={(e) => onPicked(e.target.files, true)}
                                />
                            </>
                        )}
                    </div>

                    {canUpload && (
                        <div
                            className={`dropzone${dropOver ? " over" : ""}`}
                            onClick={() => fileRef.current?.click()}
                            role="button"
                            tabIndex={0}
                        >
                            {t("把文件或文件夹拖到这里上传，或点这里选择文件，同名文件会被覆盖")}</div>
                    )}
                </>
            ) : (
                <div className="toolbar">
                    <Tag icon={<EyeOutlined/>}>{t("只读")}</Tag>
                    <span className="browser-readonly-tip">
                        {/* 分享被用户组关掉时不提「分享」，免得说了能做却找不到按钮 */}
                        {writableList.length
                            ? t(canShare
                                ? "当前目录只能读，可以下载和分享；能上传、新建、删除的位置：{p1}"
                                : "当前目录只能读，可以下载；能上传、新建、删除的位置：{p1}", { p1: writableList.join("、") })
                            : (copyable && canCopy)
                                ? t(canShare
                                    ? "你在这个桶里只有读取权限，可以下载、分享，或把文件复制到别的桶，不能在这里上传或删除"
                                    : "你在这个桶里只有读取权限，可以下载，或把文件复制到别的桶，不能在这里上传或删除")
                                : t(canShare
                                    ? "你在这个桶里只有读取权限，可以下载和分享，不能上传、复制或删除"
                                    : "你在这个桶里只有读取权限，可以下载，不能上传、复制或删除")}
                    </span>
                    {restrictedNote}
                    <div className="toolbar-spacer"/>
                    <Input
                        allowClear
                        prefix={<SearchOutlined/>}
                        placeholder={t("按前缀搜索")}
                        value={searchInput}
                        onChange={(e) => setSearchInput(e.target.value)}
                        style={{width: 260}}
                    />
                </div>
            )}

            <div className="breadcrumb-row">
                <Breadcrumb
                    items={[
                        {
                            title: (
                                <a onClick={() => navigate("/buckets")}>
                                    <FolderOpenOutlined/> {t("overview.allBuckets")}</a>
                            ),
                        },
                        {
                            title: (
                                <a onClick={() => go("")} className="mono">
                                    {bucket}
                                </a>
                            ),
                        },
                        ...crumbs.map((c) => ({
                            title: (
                                <a key={c.path} onClick={() => go(c.path)}>
                                    {c.label}
                                </a>
                            ),
                        })),
                    ]}
                />
                <div className="toolbar-spacer"/>
                <span className="browser-count">
                    {search ? t("搜到 {n} 个文件", { n: countText }) : t("共 {total} 项", { total: countText })}
                    {/* 整个桶都能看的人才告诉他桶里一共有多少；只看得到某几条路径的人只显示当前列出的条数 */}
                    {info && !info.partial && info.objects > 0 && t(" · 桶内 {n} 个文件，{size}", { n: info.objects, size: formatSize(info.size) })}
                </span>
            </div>

            <Table<Row>
                rowKey="key"
                size="middle"
                loading={loading}
                dataSource={list}
                columns={columns}
                pagination={{
                    defaultPageSize: 10,
                    showSizeChanger: true,
                    pageSizeOptions: [10, 20, 50, 100],
                    showTotal: (total) => t("共 {total} 项", { total: total }),
                }}
                scroll={{x: 1000}}
                // 勾选只用于批量删除：只读的人、或者删除被用户组关掉的人，都没必要勾
                rowSelection={canDelete ? {
                    selectedRowKeys: selected,
                    onChange: (keys) => setSelected(keys.map(String)),
                } : undefined}
                locale={{
                    emptyText: search
                        ? t("没有匹配的文件")
                        : canUpload
                            ? t("这个目录是空的，把文件拖到上面那块，或者点「上传文件」")
                            : t("这个目录是空的"),
                }}
                summary={() =>
                    truncated ? (
                        <Table.Summary.Row>
                            <Table.Summary.Cell index={0} colSpan={canDelete ? 6 : 5}>
                                <div className="browser-more">
                                    <Button
                                        type="link"
                                        icon={<FileAddOutlined/>}
                                        loading={loading}
                                        onClick={() => void fetchList({mode: "more", token: nextToken})}
                                    >
                                        {t("还有更多，接着加载")}</Button>
                                </div>
                            </Table.Summary.Cell>
                        </Table.Summary.Row>
                    ) : null
                }
            />

            {preview && <Preview object={preview} onClose={() => setPreview(null)}/>}

            <Modal
                title={t("新建文件夹")}
                open={folderOpen}
                onCancel={() => setFolderOpen(false)}
                onOk={() => void createFolder()}
                okText={t("创建")}
                cancelText={t("common.cancel")}
                destroyOnHidden
            >
                <Input
                    placeholder={t("文件夹名")}
                    value={folderName}
                    onChange={(e) => setFolderName(e.target.value)}
                    onPressEnter={() => void createFolder()}
                    prefix={prefix ? <span className="mono">{prefix}</span> : undefined}
                    autoFocus
                    style={{marginTop: 16}}
                />
            </Modal>

            <Modal
                title={
                    <span>
            {copyForm.getFieldValue("move") ? t("移动") : t("复制")} <span className="mono">{copySource?.key}</span>
          </span>
                }
                open={copyOpen}
                onCancel={() => setCopyOpen(false)}
                onOk={() => copyForm.submit()}
                okText={t("common.confirm")}
                cancelText={t("common.cancel")}
                destroyOnHidden
            >
                <Form form={copyForm} layout="vertical" requiredMark={false} onFinish={(v) => void doCopy(v)}
                      style={{marginTop: 16}}>
                    <Form.Item label={t("目标存储桶")} name="targetBucket"
                               rules={[{required: true, message: t("请选择存储桶")}]}>
                        <Select options={copyTargets.map((b) => ({value: b, label: b}))}/>
                    </Form.Item>
                    <Form.Item
                        label={t("目标路径")}
                        name="targetKey"
                        extra={t("目标位置已有同名文件时会被覆盖")}
                        rules={[{required: true, whitespace: true, message: t("请输入目标路径")}]}
                    >
                        <Input placeholder="folder/name.txt"/>
                    </Form.Item>
                    {/* 原文件删不了、或者删除被用户组关掉了，就不能移动；复制不需要原文件可写 */}
                    {sourceWritable && canMove && (
                        <Form.Item name="move" valuePropName="checked">
                            <Checkbox>{t("完成后删除原文件（相当于移动）")}</Checkbox>
                        </Form.Item>
                    )}
                </Form>
            </Modal>
        </div>
    );
};

export default Browser;
