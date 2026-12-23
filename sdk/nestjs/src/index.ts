import {
  DynamicModule,
  Global,
  Inject,
  Injectable,
  Logger,
  Module,
  OnModuleInit,
  Provider,
} from "@nestjs/common";
import {
  ArkosAdminClient,
  ArkosClient,
  ArkosOptions,
  CompletedPart,
  ObjectInfo,
  PutOptions,
  prepareBucket,
} from "@arkos/sdk";
import type { ArkosAdminOptions } from "@arkos/sdk";

export const ARKOS_OPTIONS = Symbol("ARKOS_OPTIONS");
export const ARKOS_CLIENT = Symbol("ARKOS_CLIENT");
export const ARKOS_ADMIN_CLIENT = Symbol("ARKOS_ADMIN_CLIENT");

/** forRoot 的配置：数据口的三个必填项，加上可选项。 */
export interface ArkosModuleOptions extends ArkosOptions {
  /** 管理口。配置后可以通过管理口检查、创建存储桶，也能创建公开读的桶。 */
  admin?: ArkosAdminOptions;
  /** 应用使用的存储桶名称。 */
  bucketName?: string;
  /** 启动时存储桶不存在是否自动创建，默认 false（只检查）。 */
  autoCreateBucket?: boolean;
  /** 自动创建的存储桶是否公开读，默认 false（私有）。需要同时配置 admin。 */
  bucketPublicRead?: boolean;
}

export interface ArkosAsyncOptions {
  imports?: any[];
  inject?: any[];
  useFactory: (...args: any[]) => Promise<ArkosModuleOptions> | ArkosModuleOptions;
  isGlobal?: boolean;
}

export const InjectArkos = () => Inject(ARKOS_CLIENT);

/** 注入管理口客户端。没有配置 admin 时注入到的是 undefined。 */
export const InjectArkosAdmin = () => Inject(ARKOS_ADMIN_CLIENT);

/**
 * 启动时检查配置的存储桶。
 *
 * autoCreateBucket 为 false（默认）：只检查一次，桶不存在或者检查不了都打一条警告，不影响启动。
 *
 * autoCreateBucket 为 true：桶不存在就创建；创建失败时抛出异常（失败原因是「别的实例已经建好了」除外），
 * 应用因此启动失败。
 */
@Injectable()
export class ArkosBucketInitializer implements OnModuleInit {
  private readonly logger = new Logger(ArkosBucketInitializer.name);

  constructor(
    @Inject(ARKOS_CLIENT) private readonly client: ArkosClient,
    @Inject(ARKOS_OPTIONS) private readonly options: ArkosModuleOptions,
    @Inject(ARKOS_ADMIN_CLIENT) private readonly admin: ArkosAdminClient | undefined,
  ) {}

  async onModuleInit(): Promise<void> {
    await prepareBucket(
      {
        bucket: this.options.bucketName,
        autoCreate: this.options.autoCreateBucket,
        publicRead: this.options.bucketPublicRead,
      },
      { client: this.client, admin: this.admin },
      (level, message) => {
        if (level === "warn") {
          this.logger.warn(message);
        } else {
          this.logger.log(message);
        }
      },
    );
  }
}

/**
 * 可直接通过依赖注入在任意 NestJS Service / Controller 中使用：
 * constructor(private readonly arkos: ArkosService) {}
 */
@Injectable()
export class ArkosService {
  constructor(
    @Inject(ARKOS_CLIENT) public readonly client: ArkosClient,
    @Inject(ARKOS_OPTIONS) private readonly options: ArkosModuleOptions,
  ) {}

  /** 配置里的 bucketName，没有配置时是 undefined。 */
  get bucketName(): string | undefined {
    return this.options.bucketName;
  }

  createBucket(bucket: string): Promise<void> {
    return this.client.createBucket(bucket);
  }

  /** 存储桶是否存在。没有权限、连不上服务端等情况会抛出异常。 */
  bucketExists(bucket: string): Promise<boolean> {
    return this.client.bucketExists(bucket);
  }

  deleteBucket(bucket: string): Promise<void> {
    return this.client.deleteBucket(bucket);
  }

  put(bucket: string, key: string, data: Uint8Array | Buffer | string, opts?: PutOptions): Promise<ObjectInfo> {
    return this.client.put(bucket, key, data, opts);
  }

  putFile(bucket: string, key: string, filePath: string, opts?: PutOptions): Promise<ObjectInfo> {
    return this.client.putFile(bucket, key, filePath, opts);
  }

  get(bucket: string, key: string): Promise<{ data: Buffer; info: ObjectInfo }> {
    return this.client.get(bucket, key);
  }

  head(bucket: string, key: string): Promise<ObjectInfo> {
    return this.client.head(bucket, key);
  }

  delete(bucket: string, key: string): Promise<void> {
    return this.client.delete(bucket, key);
  }

  list(bucket: string, prefix?: string): Promise<ObjectInfo[]> {
    return this.client.list(bucket, prefix);
  }

  initMultipart(bucket: string, key: string, contentType?: string): Promise<string> {
    return this.client.initMultipart(bucket, key, contentType);
  }

  uploadPart(bucket: string, key: string, uploadId: string, partNumber: number, data: Uint8Array | Buffer): Promise<CompletedPart> {
    return this.client.uploadPart(bucket, key, uploadId, partNumber, data);
  }

  completeMultipart(bucket: string, key: string, uploadId: string, parts: CompletedPart[]): Promise<ObjectInfo> {
    return this.client.completeMultipart(bucket, key, uploadId, parts);
  }

  abortMultipart(bucket: string, key: string, uploadId: string): Promise<void> {
    return this.client.abortMultipart(bucket, key, uploadId);
  }

  presignGet(bucket: string, key: string, expiresSeconds?: number): string {
    return this.client.presignGet(bucket, key, expiresSeconds);
  }

  presignPut(bucket: string, key: string, expiresSeconds?: number): string {
    return this.client.presignPut(bucket, key, expiresSeconds);
  }
}

@Global()
@Module({})
export class ArkosModule {
  static forRoot(options: ArkosModuleOptions & { isGlobal?: boolean }): DynamicModule {
    const providers: Provider[] = [
      { provide: ARKOS_OPTIONS, useValue: options },
      { provide: ARKOS_CLIENT, useValue: new ArkosClient(options) },
      {
        provide: ARKOS_ADMIN_CLIENT,
        useValue: options.admin ? new ArkosAdminClient(options.admin) : undefined,
      },
      ArkosService,
      ArkosBucketInitializer,
    ];
    return {
      module: ArkosModule,
      global: options.isGlobal ?? true,
      providers,
      exports: [ARKOS_CLIENT, ARKOS_ADMIN_CLIENT, ArkosService],
    };
  }

  static forRootAsync(options: ArkosAsyncOptions): DynamicModule {
    const optionsProvider: Provider = {
      provide: ARKOS_OPTIONS,
      useFactory: options.useFactory,
      inject: options.inject || [],
    };
    const clientProvider: Provider = {
      provide: ARKOS_CLIENT,
      useFactory: (opts: ArkosModuleOptions) => new ArkosClient(opts),
      inject: [ARKOS_OPTIONS],
    };
    const adminProvider: Provider = {
      provide: ARKOS_ADMIN_CLIENT,
      useFactory: (opts: ArkosModuleOptions) => (opts.admin ? new ArkosAdminClient(opts.admin) : undefined),
      inject: [ARKOS_OPTIONS],
    };
    return {
      module: ArkosModule,
      global: options.isGlobal ?? true,
      imports: options.imports || [],
      providers: [optionsProvider, clientProvider, adminProvider, ArkosService, ArkosBucketInitializer],
      exports: [ARKOS_CLIENT, ARKOS_ADMIN_CLIENT, ArkosService],
    };
  }
}

export {
  ArkosAdminClient,
  ArkosClient,
  ArkosOptions,
  CompletedPart,
  ObjectInfo,
  PutOptions,
  prepareBucket,
} from "@arkos/sdk";
export type {
  ArkosAdminOptions,
  CreatedKey,
  CreateKeyRequest,
  Grant,
  StartupBucketClients,
  StartupBucketLog,
  StartupBucketOptions,
} from "@arkos/sdk";
