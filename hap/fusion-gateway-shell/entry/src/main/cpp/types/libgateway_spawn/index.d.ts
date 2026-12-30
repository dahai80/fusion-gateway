export const startGatewayInProcess: (libPath: string, entryParams: string) => number;
export const stopGateway: () => void;
export const isRunning: () => boolean;
export const exitCode: () => number;
