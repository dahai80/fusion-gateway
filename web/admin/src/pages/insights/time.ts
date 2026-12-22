export const bucketDurationMS = (granularity: string): number => {
    if (granularity === "minute") return 60_000;
    if (granularity === "hour") return 60 * 60_000;
    if (granularity === "day") return 24 * 60 * 60_000;
    throw new Error(`Unsupported granularity: ${granularity}`);
};

function fixedOffsetDate(timestamp: string, timezone: string): string | null {
    if (!/^[+-]\d{2}:\d{2}$/.test(timezone)) return null;
    const hours = Number(timezone.slice(1, 3));
    const minutes = Number(timezone.slice(4, 6));
    if (hours > 23 || minutes > 59) throw new Error(`Invalid fixed-offset timezone: ${timezone}`);
    const offset = (timezone[0] === "+" ? 1 : -1) * (hours * 60 + minutes) * 60_000;
    return new Date(new Date(timestamp).getTime() + offset).toISOString();
}

interface DateParts {
    year: number;
    month: number;
    day: number;
    hour: number;
    minute: number;
    second: number;
}

function partsAt(timestamp: string, timezone: string): DateParts {
    const fixed = fixedOffsetDate(timestamp, timezone);
    if (fixed !== null) return partsAt(fixed, "UTC");
    const values: Record<string, number> = {};
    const parts = new Intl.DateTimeFormat("en-US", {
        timeZone: timezone,
        year: "numeric",
        month: "2-digit",
        day: "2-digit",
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
        hourCycle: "h23",
    }).formatToParts(new Date(timestamp));
    for (const part of parts) {
        if (part.type !== "literal") values[part.type] = Number(part.value);
    }
    return {
        year: values.year,
        month: values.month,
        day: values.day,
        hour: values.hour,
        minute: values.minute,
        second: values.second,
    };
}

function pad(value: number): string {
    return String(value).padStart(2, "0");
}

function localPrefix(parts: DateParts, granularity: string): string {
    const date = `${parts.year}-${pad(parts.month)}-${pad(parts.day)}`;
    if (granularity === "day") return date;
    if (granularity === "hour") return `${date}T${pad(parts.hour)}`;
    if (granularity === "minute") return `${date}T${pad(parts.hour)}:${pad(parts.minute)}`;
    throw new Error(`Unsupported granularity: ${granularity}`);
}

export function bucketKey(timestamp: string, timezone: string, granularity: string): string {
    if (Number.isNaN(new Date(timestamp).getTime())) throw new Error(`Invalid timestamp: ${timestamp}`);
    if (timezone === "UTC" || /^[+-]\d{2}:\d{2}$/.test(timezone)) {
        const date = new Date(fixedOffsetDate(timestamp, timezone) || timestamp);
        const utc = {
            year: date.getUTCFullYear(),
            month: date.getUTCMonth() + 1,
            day: date.getUTCDate(),
            hour: date.getUTCHours(),
            minute: date.getUTCMinutes(),
            second: date.getUTCSeconds(),
        };
        return localPrefix(utc, granularity);
    }
    const parts = partsAt(timestamp, timezone);
    const prefix = localPrefix(parts, granularity);
    if (granularity === "hour") {
        const localHour = Date.UTC(parts.year, parts.month - 1, parts.day, parts.hour);
        const offset = new Date(timestamp).getTime() - localHour;
        const sign = offset < 0 ? "-" : "+";
        const absolute = Math.abs(offset);
        const hours = Math.floor(absolute / 3_600_000);
        const minutes = Math.floor((absolute % 3_600_000) / 60_000);
        return `${prefix}:00:00${sign}${pad(hours)}:${pad(minutes)}`;
    }
    return `${prefix}:${granularity === "minute" ? "00" : ""}`.replace(/:$/, "");
}

export function anomalyBucketKey(occurrence: string, _bucketStart: string, granularity: string, timezone: string): string {
    const date = new Date(occurrence);
    if (Number.isNaN(date.getTime())) throw new Error(`Invalid anomaly occurrence: ${occurrence}`);
    if (timezone === "UTC") {
        if (granularity === "day") date.setUTCHours(0, 0, 0, 0);
        if (granularity === "hour") date.setUTCMinutes(0, 0, 0);
        if (granularity === "minute") date.setUTCSeconds(0, 0);
        return date.toISOString();
    }
    return bucketKey(occurrence, timezone, granularity);
}
