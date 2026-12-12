import { DynamicModule, Global, Inject, Injectable, Module, Provider } from "@nestjs/common";
import { ArkosClient, ArkosOptions, CompletedPart, ObjectInfo, PutOptions } from "@arkos/sdk";

export const ARKOS_OPTIONS = Symbol("ARKOS_OPTIONS");
export const ARKOS_CLIENT = Symbol("ARKOS_CLIENT");

export interface ArkosAsyncOptions {
  imports?: any[];
  inject?: any[];
  useFactory: (...args: any[]) => Promise<ArkosOptions> | ArkosOptions;
  isGlobal?: boolean;
}

export const InjectArkos = () => Inject(ARKOS_CLIENT);

/**
 * 可直接通过依赖注入在任意 NestJS Service / Controller 中使用：
 * constructor(private readonly arkos: ArkosService) {}
 */
@Injectable()
export class ArkosService {
  constructor(@Inject(ARKOS_CLIENT) public readonly client: ArkosClient) {}

  createBucket(bucket: string): Promise<void> {
    return this.client.createBucket(bucket);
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
  static forRoot(options: ArkosOptions & { isGlobal?: boolean }): DynamicModule {
    const clientProvider: Provider = {
      provide: ARKOS_CLIENT,
      useValue: new ArkosClient(options),
    };
    return {
      module: ArkosModule,
      global: options.isGlobal ?? true,
      providers: [clientProvider, ArkosService],
      exports: [ARKOS_CLIENT, ArkosService],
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
      useFactory: (opts: ArkosOptions) => new ArkosClient(opts),
      inject: [ARKOS_OPTIONS],
    };
    return {
      module: ArkosModule,
      global: options.isGlobal ?? true,
      imports: options.imports || [],
      providers: [optionsProvider, clientProvider, ArkosService],
      exports: [ARKOS_CLIENT, ArkosService],
    };
  }
}

export { ArkosAdminClient, ArkosClient, ArkosOptions, CompletedPart, ObjectInfo, PutOptions } from "@arkos/sdk";
export type { ArkosAdminOptions, CreatedKey, CreateKeyRequest, Grant } from "@arkos/sdk";
