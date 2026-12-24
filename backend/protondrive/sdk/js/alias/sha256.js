// Replaces the parts of @protontech/crypto/subtle that the SDK uses.
import { call } from "../host.js";

export const computeSHA256 = (data) => call("sha256", { data });

export const importKey = async (key) => {
    if (key.length < 32) {
        throw new Error("HMAC key is too short");
    }
    return key;
};

export const signData = (key, data) => call("hmacSHA256", { key, data });
