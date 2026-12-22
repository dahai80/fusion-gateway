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
    if (granularity === "day") return `${date}T00:00:00`;
    if (granularity === "hour") return `${date}T${pad(parts.hour)}:00:00`;
    if (granularity === "minute") return `${date}T${pad(parts.hour)}:${pad(parts.minute)}:00`;
    throw new Error(`Unsupported granularity: ${granularity}`);
}

function zoneOffset(timestamp: string, timezone: string): string {
    const parts = partsAt(timestamp, timezone);
    const local = Date.UTC(parts.year, parts.month - 1, parts.day, parts.hour, parts.minute, parts.second);
    const instant = Math.floor(new Date(timestamp).getTime() / 1000) * 1000;
    const offset = local - instant;
    const sign = offset < 0 ? "-" : "+";
    const absolute = Math.abs(offset);
    return `${sign}${pad(Math.floor(absolute / 3_600_000))}:${pad(Math.floor((absolute % 3_600_000) / 60_000))}`;
}

function namedBucketStart(timestamp: string, timezone: string, granularity: string): string {
    const parts = partsAt(timestamp, timezone);
    const prefix = localPrefix(parts, granularity);
    if (granularity !== "day") return `${prefix}${zoneOffset(timestamp, timezone)}`;
    const localMidnight = Date.UTC(parts.year, parts.month - 1, parts.day);
    let candidate = localMidnight;
    for (let attempt = 0; attempt < 4; attempt += 1) {
        const actual = partsAt(new Date(candidate).toISOString(), timezone);
        const actualLocal = Date.UTC(actual.year, actual.month - 1, actual.day, actual.hour, actual.minute, actual.second);
        const correction = localMidnight - actualLocal;
        candidate += correction;
        if (correction === 0) return `${prefix}${zoneOffset(new Date(candidate).toISOString(), timezone)}`;
    }
    throw new Error(`Unable to resolve day start in timezone: ${timezone}`);
}

export function absoluteDayStart(timestamp: string, timezone: string): string {
    if (Number.isNaN(new Date(timestamp).getTime())) throw new Error(`Invalid timestamp: ${timestamp}`);
    if (timezone === "UTC") {
        const date = new Date(timestamp);
        date.setUTCHours(0, 0, 0, 0);
        return date.toISOString();
    }
    if (/^[+-]\d{2}:\d{2}$/.test(timezone)) {
        const local = new Date(fixedOffsetDate(timestamp, timezone) as string);
        local.setUTCHours(0, 0, 0, 0);
        const offset = new Date(fixedOffsetDate(timestamp, timezone) as string).getTime() - new Date(timestamp).getTime();
        return new Date(local.getTime() - offset).toISOString();
    }
    return namedBucketStart(timestamp, timezone, "day");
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
        if (granularity === "day") return localPrefix(utc, granularity).slice(0, 10);
        if (granularity === "hour") return localPrefix(utc, granularity).slice(0, 13);
        return localPrefix(utc, granularity).slice(0, 16);
    }
    return namedBucketStart(timestamp, timezone, granularity);
}

export function nextBucketStart(bucketStart: string, granularity: string, timezone: string): string {
    const instant = new Date(bucketStart);
    if (Number.isNaN(instant.getTime())) throw new Error(`Invalid bucket start: ${bucketStart}`);
    if (granularity !== "day") return new Date(instant.getTime() + bucketDurationMS(granularity)).toISOString();
    if (timezone === "UTC" || /^[+-]\d{2}:\d{2}$/.test(timezone)) return new Date(instant.getTime() + 86_400_000).toISOString();
    const parts = partsAt(bucketStart, timezone);
    const nextLocal = new Date(Date.UTC(parts.year, parts.month - 1, parts.day + 1));
    let candidate = nextLocal.getTime();
    for (let attempt = 0; attempt < 4; attempt += 1) {
        const actual = partsAt(new Date(candidate).toISOString(), timezone);
        const actualLocal = Date.UTC(actual.year, actual.month - 1, actual.day, actual.hour, actual.minute, actual.second);
        const correction = nextLocal.getTime() - actualLocal;
        candidate += correction;
        if (correction === 0) return namedBucketStart(new Date(candidate).toISOString(), timezone, "day");
    }
    throw new Error(`Unable to resolve next day in timezone: ${timezone}`);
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
