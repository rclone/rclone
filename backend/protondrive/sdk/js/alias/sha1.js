// Replaces the parts of @noble/hashes that the SDK uses.
import { callSync } from "../host.js";

const release = new FinalizationRegistry((id) => callSync("sha1Free", id));

class SHA1 {
    constructor() {
        this.id = callSync("sha1New");
        release.register(this, this.id);
    }
    update(data) {
        callSync("sha1Update", this.id, data);
        return this;
    }
    digest() {
        return new Uint8Array(callSync("sha1Sum", this.id));
    }
}

export const sha1 = { create: () => new SHA1() };
export const bytesToHex = (bytes) => bytes.toHex();
