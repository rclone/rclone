// Replaces the parts of @noble/hashes that the SDK uses.
import { callSync } from "../host.js";

class SHA1 {
    #hash = callSync("sha1New");
    update(data) {
        callSync("sha1Update", this.#hash, data);
        return this;
    }
    digest() {
        return new Uint8Array(callSync("sha1Sum", this.#hash));
    }
}

export const sha1 = { create: () => new SHA1() };
export const bytesToHex = (bytes) => bytes.toHex();
