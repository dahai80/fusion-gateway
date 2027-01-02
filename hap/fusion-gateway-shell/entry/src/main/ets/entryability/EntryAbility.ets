import UIAbility from '@ohos.app.ability.UIAbility';
import hilog from '@ohos.hilog';
import window from '@ohos.window';
import { GatewayManager } from '../gateway/GatewayManager';

const TAG = 'fusion-gateway-shell';

export default class EntryAbility extends UIAbility {
    private gatewayManager: GatewayManager | undefined = undefined;

    onCreate(): void {
        hilog.info(0x0000, TAG, 'EntryAbility onCreate');
        // this.context is only assigned by the framework by the time onCreate
        // runs — constructing the manager in the field initializer captured
        // undefined and crashed init() with "Cannot read property filesDir".
        this.gatewayManager = new GatewayManager(this.context);
        AppStorage.setOrCreate('gatewayManager', this.gatewayManager);
    }

    onDestroy(): void {
        hilog.info(0x0000, TAG, 'EntryAbility onDestroy, stopping gateway');
        this.gatewayManager?.stop();
    }

    onWindowStageCreate(windowStage: window.WindowStage): void {
        windowStage.loadContent('pages/Index', (err) => {
            if (err.code) {
                hilog.error(0x0000, TAG, 'loadContent failed: %{public}s', JSON.stringify(err));
                return;
            }
            hilog.info(0x0000, TAG, 'loadContent ok');
            // Auto-start so a headless smoke test (aa start + healthz poll)
            // works without anyone tapping the UI button.
            this.autoStartGateway();
        });
    }

    private autoStartGateway(): void {
        const manager = this.gatewayManager;
        if (!manager) {
            hilog.error(0x0000, TAG, 'autoStart: no gatewayManager');
            return;
        }
        manager.init().then(() => {
            return manager.start();
        }).then((pid: number) => {
            hilog.info(0x0000, TAG, 'autoStart ok, pid %{public}d', pid);
        }).catch((e: object) => {
            hilog.error(0x0000, TAG, 'autoStart failed: %{public}s', JSON.stringify(e));
        });
    }
}
