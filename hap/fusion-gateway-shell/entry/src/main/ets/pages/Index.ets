import { GatewayManager } from '../gateway/GatewayManager';
import http from '@ohos.net.http';
import { BusinessError } from '@ohos.base';

@Entry
@Component
struct Index {
    @State status: string = 'idle';
    @State health: string = 'not checked';
    private manager: GatewayManager | undefined = AppStorage.get<GatewayManager>('gatewayManager');

    async startGateway(): Promise<void> {
        if (!this.manager) {
            this.status = 'manager unavailable';
            return;
        }
        try {
            await this.manager.init();
            const pid = await this.manager.start();
            this.status = pid > 0 ? `started (pid ${pid})` : 'start failed';
        } catch (e) {
            const err = e as BusinessError;
            this.status = `error: ${err.code} ${err.message}`;
        }
    }

    stopGateway(): void {
        if (!this.manager) {
            return;
        }
        this.manager.stop();
        this.status = 'stopped';
    }

    async checkHealth(): Promise<void> {
        try {
            const client = http.createHttp();
            const resp = await client.request('http://127.0.0.1:11432/healthz', { method: http.RequestMethod.GET });
            this.health = resp.responseCode === 200 ? 'healthy (200)' : `http ${resp.responseCode}`;
            client.destroy();
        } catch (e) {
            const err = e as BusinessError;
            this.health = `unreachable: ${err.code} ${err.message}`;
        }
    }

    build() {
        Column({ space: 16 }) {
            Text('fusion-gateway')
                .fontSize(24)
                .fontWeight(FontWeight.Bold)
            Text(`status: ${this.status}`)
                .fontSize(16)
            Text(`health: ${this.health}`)
                .fontSize(16)
            Button('Start gateway')
                .width('80%')
                .onClick(() => this.startGateway())
            Button('Stop gateway')
                .width('80%')
                .onClick(() => this.stopGateway())
            Button('Check /healthz')
                .width('80%')
                .onClick(() => this.checkHealth())
        }
        .width('100%')
        .height('100%')
        .justifyContent(FlexAlign.Center)
    }
}
