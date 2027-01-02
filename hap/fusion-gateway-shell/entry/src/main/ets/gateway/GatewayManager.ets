import { startGatewayInProcess, stopGateway, isRunning } from 'libgateway_spawn.so';
import common from '@ohos.app.ability.common';
import fs from '@ohos.file.fs';
import hilog from '@ohos.hilog';
import { BusinessError } from '@ohos.base';

const TAG = 'GatewayManager';
// SELinux denies execv of any app-shipped binary (sandbox files/ and the
// native lib dir both return EACCES) and startNativeChildProcess returns 801
// on phones (PC/2-in-1/tablet only). The gateway therefore runs INSIDE this
// process: libgateway_spawn.so dlopens the Go c-shared libgateway.so and
// calls its Main on a pthread; SIGTERM to self is intercepted by Go's
// signal.Notify for graceful shutdown.
const CONFIG_NAME = 'config.ohos.yaml';

export class GatewayManager {
    private context: common.Context;
    private pid: number = -1;
    private filesDir: string = '';

    constructor(context: common.Context) {
        this.context = context;
    }

    async init(): Promise<string> {
        this.filesDir = this.context.filesDir;
        try {
            const configPath = `${this.filesDir}/${CONFIG_NAME}`;
            await this.extractAsset(CONFIG_NAME, configPath);
        } catch (e) {
            const err = e as BusinessError;
            hilog.error(0x0000, TAG, 'extractAsset failed code %{public}d msg %{public}s', err.code, err.message);
            throw new Error(`extractAsset failed: code=${err.code} msg=${err.message}`);
        }
        hilog.info(0x0000, TAG, 'config extracted to %{public}s', this.filesDir);
        return this.filesDir;
    }

    private async extractAsset(name: string, destPath: string): Promise<void> {
        // Rawfile is read via the resource manager; dest is overwritten each
        // launch so a HAP upgrade always refreshes the payload.
        const raw = await this.context.resourceManager.getRawFileContent(name);
        hilog.info(0x0000, TAG, 'rawfile %{public}s len %{public}d', name, raw.byteLength);
        const file = fs.openSync(destPath, fs.OpenMode.READ_WRITE | fs.OpenMode.CREATE | fs.OpenMode.TRUNC);
        const buf = raw.buffer.slice(raw.byteOffset, raw.byteOffset + raw.byteLength) as ArrayBuffer;
        fs.writeSync(file.fd, buf);
        fs.closeSync(file.fd);
    }

    private libPath(): string {
        // nativeLibraryPath is usually absolute (e.g.
        // /data/storage/el1/bundle/libs/arm64); join only when relative.
        const rel = this.context.applicationInfo.nativeLibraryPath;
        if (rel && rel.startsWith('/')) {
            return `${rel}/libgateway.so`;
        }
        return `${this.context.bundleCodeDir}/${rel}/libgateway.so`;
    }

    // Returns the host pid (the gateway shares this process).
    async start(): Promise<number> {
        if (this.running()) {
            hilog.info(0x0000, TAG, 'gateway already running in-process');
            return this.pid;
        }
        const entryParams = JSON.stringify({ config: `${this.filesDir}/${CONFIG_NAME}`, home: this.filesDir });
        try {
            const pid: number = startGatewayInProcess(this.libPath(), entryParams);
            this.pid = pid;
            hilog.info(0x0000, TAG, 'gateway started in-process pid %{public}d', pid);
            AppStorage.setOrCreate('gatewayPid', pid);
            return pid;
        } catch (e) {
            const err = e as BusinessError;
            hilog.error(0x0000, TAG, 'startGatewayInProcess failed %{public}s', err.message);
            throw new Error(`startGatewayInProcess failed: msg=${err.message}`);
        }
    }

    stop(): void {
        if (this.running()) {
            stopGateway();
            hilog.info(0x0000, TAG, 'SIGTERM sent to self for graceful shutdown');
            this.pid = -1;
            AppStorage.setOrCreate('gatewayPid', -1);
        }
    }

    running(): boolean {
        return isRunning();
    }

    statusText(): string {
        return this.running() ? `running (pid ${this.pid})` : 'stopped';
    }
}
