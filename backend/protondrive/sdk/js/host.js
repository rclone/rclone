// The interface to Go, and the parts of the web platform which the SDK needs
// but QuickJS doesn't have.
//
// Go provides the function __host(op, ...args). Asynchronous operations take
// an ID and are completed by Go calling __deliver with the same ID. Values
// are passed as JSON, in which binary data is replaced by a reference to one
// of the ArrayBuffers that follow it.
import { ReadableStream, TransformStream, WritableStream } from "web-streams-polyfill";

export const callSync = (op, ...args) => __host(op, ...args);

export function encode(value) {
    const buffers = [];
    const json = JSON.stringify(value, (_, v) =>
        v instanceof ArrayBuffer || ArrayBuffer.isView(v) ? { $bytes: buffers.push(v) - 1 } : v,
    );
    return [json ?? "null", ...buffers];
}

export function decode(json, buffers) {
    if (buffers.length === 0) {
        return JSON.parse(json);
    }
    return JSON.parse(json, (_, v) => (v?.$bytes !== undefined ? new Uint8Array(buffers[v.$bytes]) : v));
}

const pending = new Map();
let lastID = 0;

// call runs op in Go without blocking JavaScript.
export function call(op, args, signal) {
    return new Promise((resolve, reject) => {
        const id = String(++lastID);
        const abort = () => callSync("cancel", id);
        // Holding on to args keeps the keys in it from being released
        const done = () => signal?.removeEventListener("abort", abort);
        pending.set(id, { resolve, reject, done, args });
        try {
            callSync("async", op, id, ...encode(args));
        } catch (error) {
            pending.delete(id);
            throw error;
        }
        if (signal?.aborted) {
            abort();
        }
        signal?.addEventListener("abort", abort);
    });
}

globalThis.__deliver = (id, error, json, ...buffers) => {
    const { resolve, reject, done } = pending.get(id);
    pending.delete(id);
    done();
    if (error) {
        const { name, message } = JSON.parse(error);
        reject(Object.assign(new Error(message), { name }));
    } else {
        resolve(decode(json, buffers));
    }
};

const timers = new Map();

globalThis.__timer = (id) => {
    const callback = timers.get(id);
    timers.delete(id);
    callback?.();
};

globalThis.setTimeout = (callback, ms, ...args) => {
    const id = String(++lastID);
    timers.set(id, () => callback(...args));
    callSync("setTimeout", id, String(Math.max(0, Math.ceil(ms || 0))));
    return id;
};

globalThis.clearTimeout = (id) => {
    if (timers.delete(id)) {
        callSync("clearTimeout", id);
    }
};

const abortError = () => Object.assign(new Error("The operation was aborted"), { name: "AbortError" });

class AbortSignal {
    aborted = false;
    reason = undefined;
    #listeners = new Map();
    addEventListener(_type, listener, options) {
        this.#listeners.set(listener, options);
    }
    removeEventListener(_type, listener) {
        this.#listeners.delete(listener);
    }
    throwIfAborted() {
        if (this.aborted) {
            throw this.reason;
        }
    }
    _abort(reason) {
        if (this.aborted) {
            return;
        }
        this.aborted = true;
        this.reason = reason;
        const listeners = [...this.#listeners.keys()];
        this.#listeners.clear();
        for (const listener of listeners) {
            listener({ type: "abort", target: this });
        }
    }
}

class AbortController {
    signal = new AbortSignal();
    abort(reason = abortError()) {
        this.signal._abort(reason);
    }
}

class Headers {
    #values = new Map();
    constructor(init = {}) {
        for (const [name, value] of Symbol.iterator in init ? init : Object.entries(init)) {
            this.set(name, value);
        }
    }
    get(name) {
        return this.#values.get(name.toLowerCase()) ?? null;
    }
    has(name) {
        return this.#values.has(name.toLowerCase());
    }
    set(name, value) {
        this.#values.set(name.toLowerCase(), String(value));
    }
    delete(name) {
        this.#values.delete(name.toLowerCase());
    }
    entries() {
        return this.#values.entries();
    }
    [Symbol.iterator]() {
        return this.entries();
    }
}

// Response holds a body that Go has read completely.
class Response {
    #data;
    constructor(data, { status, statusText, headers }) {
        this.#data = data;
        this.status = status;
        this.statusText = statusText;
        this.headers = new Headers(headers);
    }
    get ok() {
        return this.status >= 200 && this.status < 300;
    }
    get body() {
        const data = this.#data;
        return new ReadableStream({
            start(controller) {
                if (data.length > 0) {
                    controller.enqueue(data);
                }
                controller.close();
            },
        });
    }
    async text() {
        return new TextDecoder().decode(this.#data);
    }
    async json() {
        return JSON.parse(await this.text());
    }
}

class Blob {
    constructor(parts = [], { type = "" } = {}) {
        if (parts.length !== 1) {
            throw new Error("Blob needs exactly one part");
        }
        this.data = typeof parts[0] === "string" ? new TextEncoder().encode(parts[0]) : parts[0];
        this.type = type;
        this.size = this.data.length;
    }
}

class FormData {
    fields = [];
    append(name, value, fileName) {
        const isBlob = value instanceof Blob;
        this.fields.push({
            name,
            fileName,
            type: isBlob ? value.type : undefined,
            data: isBlob ? value.data : new TextEncoder().encode(String(value)),
        });
    }
    set(name, value, fileName) {
        this.fields = this.fields.filter((field) => field.name !== name);
        this.append(name, value, fileName);
    }
}

class TextEncoder {
    encode(text = "") {
        return new Uint8Array(callSync("utf8Encode", text));
    }
}

class TextDecoder {
    #fatal;
    constructor(encoding = "utf-8", { fatal = false } = {}) {
        if (!/^utf-?8$/i.test(encoding)) {
            throw new RangeError(`Unsupported encoding ${encoding}`);
        }
        this.#fatal = fatal;
    }
    decode(data = new Uint8Array()) {
        return callSync("utf8Decode", data, this.#fatal ? "fatal" : "");
    }
}

class URLSearchParams {
    #params = [];
    constructor(init = {}) {
        this.#params = Object.entries(init);
    }
    append(name, value) {
        this.#params.push([name, value]);
    }
    set(name, value) {
        this.#params = this.#params.filter(([n]) => n !== name);
        this.append(name, value);
    }
    toString() {
        return this.#params.map((param) => param.map(encodeURIComponent).join("=")).join("&");
    }
}

Array.fromAsync ??= async (iterable) => {
    const items = [];
    for await (const item of iterable) {
        items.push(item);
    }
    return items;
};

Object.assign(globalThis, {
    AbortController,
    AbortSignal,
    Blob,
    FormData,
    Headers,
    ReadableStream,
    Response,
    TextDecoder,
    TextEncoder,
    TransformStream,
    URLSearchParams,
    WritableStream,
    performance: { now: () => Date.now() },
    crypto: {
        getRandomValues(array) {
            array.set(new Uint8Array(callSync("random", String(array.length))));
            return array;
        },
    },
});

globalThis.console ??= {};
for (const level of ["debug", "info", "log", "warn", "error"]) {
    console[level] = (...args) => callSync("log", level === "log" ? "info" : level, args.join(" "));
}
