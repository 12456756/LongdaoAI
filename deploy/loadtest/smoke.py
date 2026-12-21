import base64
import hashlib
import json
import subprocess
import time
import urllib.error
import urllib.request
import uuid
from decimal import Decimal
from pathlib import Path

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ed25519, padding, rsa
from cryptography.hazmat.primitives.ciphers.aead import AESGCM


BASE = "http://127.0.0.1:18083"
MOCK = "http://172.30.83.1:18084"
MODELS = {"chat": "loadtest-text", "image": "gpt-image-2-1k", "video": "seedance-2.0"}
CONFIG_PATH = Path("/www/longdao/loadtest/compose.json")
INTEGRATION = "longdao-loadtest-smoke"
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def call(method, path, data=None, headers=None):
    body = None if data is None else json.dumps(data, separators=(",", ":")).encode()
    return send(method, path, body, headers)


def send(method, path, body, headers=None):
    req = urllib.request.Request(BASE + path, data=body, method=method,
                                 headers={"Content-Type": "application/json", **(headers or {})})
    try:
        with OPENER.open(req, timeout=15) as response:
            return json.load(response)
    except urllib.error.HTTPError as error:
        detail = json.loads(error.read())
        reason = detail.get("error") or detail.get("reason") or detail.get("message") or {}
        if isinstance(reason, dict):
            reason = {k: reason[k] for k in ("code", "type", "message", "stage") if k in reason}
        raise RuntimeError(f"{method} {path}: HTTP {error.code} {reason}") from None


def pub(key):
    return key.public_key().public_bytes(serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo).decode()


def b64decode(value):
    return base64.urlsafe_b64decode(value + "=" * (-len(value) % 4))


def decrypt(jwe, key):
    header, wrapped, iv, ciphertext, tag = jwe.split(".")
    cek = key.decrypt(b64decode(wrapped), padding.OAEP(mgf=padding.MGF1(hashes.SHA256()),
                                                     algorithm=hashes.SHA256(), label=None))
    return json.loads(AESGCM(cek).decrypt(b64decode(iv), b64decode(ciphertext) + b64decode(tag), header.encode()))


def signed(signing, key_id, method, path, data=None, extra=None):
    headers = {"Content-Type": "application/json", "X-SEP-Version": "1", "X-SEP-Key-ID": key_id,
               "X-SEP-Timestamp": str(int(time.time())), "X-SEP-Nonce": str(uuid.uuid4()), **(extra or {})}
    body = None if data is None else json.dumps(data, separators=(",", ":")).encode()
    fields = ["sep-v1", key_id, headers["X-SEP-Timestamp"], headers["X-SEP-Nonce"], method, path,
              hashlib.sha256(body or b"").hexdigest(), hashlib.sha256(headers.get("Authorization", "").encode()).hexdigest()]
    fields += [headers.get(k, "") for k in ("X-SEP-Enterprise-ID", "X-SEP-Execution-ID", "Idempotency-Key",
                                           "Content-Type", "X-SEP-Quote-ID", "X-Video-Operation")]
    headers["X-SEP-Signature"] = base64.urlsafe_b64encode(signing.sign("\n".join(fields).encode())).decode().rstrip("=")
    return send(method, path, body, headers)


def clear_smoke_identity():
    subprocess.run(
        ["docker", "-H", "unix:///run/longdao-docker.sock", "exec", "longdao-loadtest-postgres",
         "psql", "-U", "sub2api", "-d", "longdao_loadtest", "-v", "ON_ERROR_STOP=1", "-q",
         "-c", "DELETE FROM settings WHERE key='sep_integration_v1' AND value::jsonb->>'integration_id'='longdao-loadtest-smoke'"],
        check=True,
    )


def main():
    env = json.loads(CONFIG_PATH.read_text())["services"]["app"]["environment"]
    login = call("POST", "/api/v1/auth/login", {"email": env["ADMIN_EMAIL"], "password": env["ADMIN_PASSWORD"]})
    auth = {"Authorization": "Bearer " + login["data"]["access_token"]}

    def admin(method, path, body=None):
        result = call(method, "/api/v1/admin" + path, body, auth)
        return result.get("data", result)

    previous = admin("GET", "/sep/config")
    assert not previous["enabled"] and not previous["integration_id"], "Test integration already configured"
    groups = {}
    for kind in MODELS:
        name = "loadtest-" + kind
        existing = next((g for g in admin("GET", "/groups/all") if g["name"] == name), None)
        groups[kind] = (existing or admin("POST", "/groups", {
            "name": name, "platform": "openai", "subscription_type": "standard", "rate_multiplier": 1,
            "allow_image_generation": kind != "chat", "rpm_limit": 60,
        }))["id"]
    admin("PUT", "/settings", {"platform_usd_to_cny_rate": "7.20"})

    def price(kind, mode, items):
        return {"model": MODELS[kind], "mode": mode, "discount": "1", "markup": "1", "items": items, "policy": {}}

    def item(kind, tier, unit, amount):
        return {"kind": kind, "tier": tier, "unit": unit, "amount": amount}

    prices = [
        price("chat", "token", [item("input", "", "USD/MTok", "2"), item("output", "", "USD/MTok", "8")]),
        price("image", "image", [item("image", "1K", "USD/image", "0.04")]),
        price("video", "video", [item("video", "720p", "USD/second", "0.02")]),
    ]
    existing = next((a for a in admin("GET", "/accounts?page_size=100")["items"] if a["name"] == "loadtest-mock"), None)
    if existing is None:
        company = admin("POST", "/upstream-companies", {"name": "loadtest-mock"})
        existing = admin("POST", "/accounts", {
            "name": "loadtest-mock", "platform": "openai", "type": "apikey", "concurrency": 8,
            "priority": 1, "rate_multiplier": 1, "group_ids": list(groups.values()),
            "credentials": {"api_key": "loadtest-mock-placeholder", "base_url": MOCK,
                            "model_mapping": {m: m for m in MODELS.values()}},
            "upstream_company_id": company["id"], "model_prices": prices,
        })
        for p in admin("GET", f"/accounts/{existing['id']}/model-prices")["prices"]:
            admin("PUT", "/model-pricing/base-price", {"model": p["model"], "source_price_id": p["id"],
                                                      "source_revision": p["revision"], "expected_version": 0})
    channel = next((c for c in admin("GET", "/channels?page_size=100")["items"] if c["name"] == "loadtest-mock"), None)
    if channel is None:
        admin("POST", "/channels", {"name": "loadtest-mock", "group_ids": list(groups.values()),
                                    "billing_model_source": "requested"})
    print(f"Fixtures ready: groups {groups}, account {existing['id']}", flush=True)

    stamp = uuid.uuid4().hex[:12]
    signing = ed25519.Ed25519PrivateKey.generate()
    encryption = rsa.generate_private_key(public_exponent=65537, key_size=3072)
    cfg = {"enabled": True, "integration_id": INTEGRATION, "signing_key_id": f"sign-{stamp}",
           "signing_public_key": pub(signing), "encryption_key_id": f"enc-{stamp}",
           "encryption_public_key": pub(encryption), **{f"{k}_group_id": v for k, v in groups.items()}}
    eid = f"smoke-{stamp}"
    service = "/api/v1/sep"

    def sep(method, path, data=None, extra=None):
        return signed(signing, cfg["signing_key_id"], method, path, data, extra)

    def post(path, data, request_id):
        return sep("POST", service + path, data, {"Idempotency-Key": request_id})

    def query_bill(execution):
        for _ in range(30):
            bill = sep("GET", service + f"/executions/{execution}/billing")
            if bill["fee_status"] == "final":
                return bill
            time.sleep(0.3)
        raise RuntimeError(f"Bill did not finalize for {execution}")

    def settle(execution, bill):
        sid = f"settle-{execution}"
        decision = {"contract_version": 1, "enterprise_id": eid, "settlement_id": sid, "bill_id": bill["bill_id"],
                    "bill_version": bill["bill_version"], "currency": "CNY", "gross_cny": bill["gross_cny"],
                    "free_cny": "0.000000", "paid_cny": bill["gross_cny"]}
        path = f"/executions/{execution}/settlement"
        first = post(path, decision, sid)
        assert post(path, decision, sid)["ledger_entry_id"] == first["ledger_entry_id"]

    admin("PUT", "/sep/config", cfg)
    try:
        reg = {"enterprise_id": eid, "registration_ref": f"reg-{stamp}", "company_name": "Loadtest smoke",
               "admin_email": f"smoke-{stamp}@example.test", "encryption_key_id": cfg["encryption_key_id"]}
        created = post("/enterprises", reg, reg["registration_ref"])
        assert len(created["credentials"]) == 3
        credential = {c["type"]: decrypt(c["encrypted_key"], encryption)["key"] for c in created["credentials"]}
        print("Enterprise registered; three credentials decrypted", flush=True)

        def headers(kind, exec_id=None, extra=None):
            return {"Authorization": "Bearer " + credential[kind], "X-SEP-Enterprise-ID": eid,
                    **({"X-SEP-Execution-ID": exec_id} if exec_id else {}), **(extra or {})}

        for kind, model in MODELS.items():
            models = sep("GET", "/v1/models", extra=headers(kind))
            assert model in {m["id"] for m in models["data"]}, (kind, models)
        transfer = {"contract_version": 1, "enterprise_id": eid, "transfer_id": f"credit-{stamp}", "currency": "CNY",
                    "direction": "credit_compute", "amount_cny": "1.000000", "funding_ref": f"fund-{stamp}"}
        post("/transfers", transfer, transfer["transfer_id"])
        chat = f"chat-{stamp}"
        response = sep("POST", "/v1/responses", {"model": MODELS["chat"], "input": "smoke"}, headers("chat", chat))
        assert response["status"] == "completed"
        chat_bill = query_bill(chat)
        assert Decimal(chat_bill["gross_cny"]) == Decimal("0.004320"), chat_bill["gross_cny"]
        settle(chat, chat_bill)
        print("Responses completed, CNY 0.004320 settled once", flush=True)

        spec = {"model": MODELS["image"], "operation": "generate", "size": "1024x1024", "quality": "medium", "n": 1}
        image_quote = sep("POST", "/v1/sub2api/images/pricing", spec, headers("image"))
        assert image_quote["currency"] == "CNY" and image_quote["amount_cny"] == "0.288000", image_quote
        video_quote = sep("POST", "/v1/sub2api/videos/pricing", {
            "model": MODELS["video"], "operation": "text-to-video", "resolution": "720p", "duration_seconds": 4,
        }, headers("video"))
        assert video_quote["currency"] == "CNY" and video_quote["amount_cny"] == "0.576000", video_quote
        print("Image quote CNY 0.288000; video quote CNY 0.576000", flush=True)
        image = f"image-{stamp}"
        spec.pop("operation")
        generated = sep("POST", "/v1/images/generations", {**spec, "prompt": "smoke", "response_format": "b64_json"},
                        headers("image", image, {"X-SEP-Quote-ID": image_quote["pricing_version"]}))
        assert generated["data"][0]["b64_json"]
        image_bill = query_bill(image)
        assert image_bill["gross_cny"] == image_quote["amount_cny"], image_bill["gross_cny"]
        settle(image, image_bill)
        balance = sep("GET", service + f"/enterprises/{eid}/balance")
        assert balance["available_paid_cny"] == "0.707680", balance["available_paid_cny"]
        print("Image generated and settled once; final test balance CNY 0.707680", flush=True)
    finally:
        admin("PUT", "/sep/config", {**cfg, "enabled": False})
        clear_smoke_identity()


if __name__ == "__main__":
    main()
