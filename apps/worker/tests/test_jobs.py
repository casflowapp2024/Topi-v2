"""Flujo de un job: last_run y solape, idempotencia (sin llamar a Gemini para lo ya visto),
clasificación de errores, reintentos y dry run. Gmail, Gemini y la API son dobles en memoria."""

from datetime import datetime, timedelta, timezone

import pytest
from google.auth.exceptions import RefreshError

from tests.fakes import FakeApi, FakeDB, FakeExtractor, FakeProvider, job
from worker.config import Settings
from worker.extractors.base import LlmUsage
from worker.jobs import JobProcessor, first_day_of_month
from worker.providers.base import EmailMessage

NOW = datetime(2026, 10, 20, 15, 0, tzinfo=timezone.utc)
LAST_RUN = datetime(2026, 10, 17, 9, 0, tzinfo=timezone.utc)
SENDER = "a@banco.co,b@banco.co"


def settings(**overrides):
    base = {"DATABASE_URL": "x", "API_BASE_URL": "http://api", "INTERNAL_API_KEY": "k"}
    s = Settings.from_env(base)
    return s.__class__(**{**s.__dict__, **overrides})


def email(message_id, body, minutes_after_last_run=30):
    return EmailMessage(id=message_id, subject=f"Asunto {message_id}", sender="a@banco.co",
                        received_at=LAST_RUN + timedelta(minutes=minutes_after_last_run), body=body)


def make(messages, extractor=None, list_error=None, **settings_overrides):
    db, api = FakeDB(), FakeApi()
    db.set_last_run(7, SENDER, LAST_RUN)
    provider = FakeProvider(messages, list_error)
    extractor = extractor or FakeExtractor()
    processor = JobProcessor(settings(**settings_overrides), db, api, extractor,
                             provider_factory=lambda name, tokens, s: provider, now=lambda: NOW)
    return processor, db, api, provider, extractor


MESSAGES = [
    email("m1", "TX:1111:50000"),
    email("m2", "TX:9999:20000"),         # 4 dígitos que no son de ninguna cuenta
    email("m3", "Promoción de puntos"),   # no es transacción
]


def test_reads_from_last_run_minus_overlap_and_moves_it():
    processor, db, api, provider, _ = make(MESSAGES)

    assert processor.handle(job()) == "done"

    senders, since = provider.list_calls[0]
    assert senders == ["a@banco.co", "b@banco.co"]           # hallazgo 2
    assert since == LAST_RUN - timedelta(minutes=60)         # solape SYNC_OVERLAP_MINUTES
    assert db.get_last_run(7, SENDER) == NOW                 # hora de inicio del listado
    assert db.jobs[1]["status"] == "done"


def test_without_state_reads_from_first_day_of_month_bogota():
    processor, db, _, provider, _ = make([])
    db.last_runs.clear()

    processor.handle(job())

    expected = first_day_of_month(NOW, "America/Bogota") - timedelta(minutes=60)
    assert provider.list_calls[0][1] == expected
    assert expected == datetime(2026, 10, 1, 4, 0, tzinfo=timezone.utc)  # 1-oct 00:00 COT - 60 min


def test_creates_transactions_with_source_message_id_and_should_verify():
    processor, db, api, _, _ = make(MESSAGES)

    processor.handle(job())

    sent = api.create_calls[0]
    assert [t["source_message_id"] for t in sent] == ["m1", "m2"]
    assert sent[0] == {"account_id": 11, "description": "Compra m1", "expense": True, "amount": 50000.0,
                       "date": "2026-10-17 09:30:00 +0000", "should_verify": False, "source_message_id": "m1",
                       "source_account_hint": "1111"}
    assert sent[1]["account_id"] == 11 and sent[1]["should_verify"] is True  # regla de map_account_ids
    assert db.processed[(7, "m1")]["status"] == "transaction"
    assert db.processed[(7, "m1")]["transaction_ids"] == [api.created[("u1", "m1")]]
    assert db.processed[(7, "m3")]["status"] == "no_transaction"


def test_second_run_skips_seen_messages_without_calling_the_extractor():
    processor, db, api, _, extractor = make(MESSAGES)
    processor.handle(job(job_id=1))
    assert extractor.calls == ["m1", "m2", "m3"]

    processor.handle(job(job_id=2))

    assert extractor.calls == ["m1", "m2", "m3"], "ni una llamada más a Gemini"
    assert len(api.create_calls) == 1, "nada nuevo que crear"
    assert len(api.created) == 2


def test_reprocessing_never_duplicates_even_if_processed_emails_was_lost():
    processor, db, api, _, _ = make(MESSAGES)
    processor.handle(job(job_id=1))
    db.processed.clear()  # p. ej. limpieza por retención o crash entre la API y el UPDATE
    db.set_last_run(7, SENDER, LAST_RUN)  # y la ventana vuelve a incluir los mismos correos

    processor.handle(job(job_id=2))

    assert len(api.created) == 2, "la API omite por source_message_id"
    assert db.processed[(7, "m1")]["status"] == "transaction"


def test_gemini_503_retries_only_the_failed_message_and_keeps_last_run():
    from google.genai import errors as genai_errors

    overloaded = genai_errors.ServerError(503, {"error": {"code": 503, "message": "overloaded", "status": "UNAVAILABLE"}})
    extractor = FakeExtractor(fail_for={"m2": overloaded})
    processor, db, api, _, _ = make(MESSAGES, extractor=extractor)

    assert processor.handle(job(attempts=1)) == "retry"

    assert db.jobs[1] == {"status": "pending", "error": db.jobs[1]["error"], "delay": 60}   # backoff 1 min
    assert db.get_last_run(7, SENDER) == LAST_RUN, "no se mueve last_run si algo falló"
    assert api.errors == [], "un 503 de Gemini no marca la conexión"
    assert db.processed[(7, "m2")]["status"] == "error"
    assert ("u1", "m1") in api.created, "lo que sí salió se crea"

    extractor.fail_for.clear()
    assert processor.handle(job(job_id=2, attempts=2)) == "done"
    assert extractor.calls == ["m1", "m2", "m3", "m2"], "solo se reintenta el mensaje que falló"
    assert db.get_last_run(7, SENDER) == NOW


@pytest.mark.parametrize("attempt, expected, delay", [(1, "retry", 60), (2, "retry", 300), (3, "failed", None)])
def test_backoff_and_max_attempts(attempt, expected, delay):
    processor, db, api, _, _ = make([], list_error=ConnectionError("reset by peer"))

    assert processor.handle(job(attempts=attempt)) == expected

    assert db.jobs[1].get("delay") == delay
    assert api.errors == []


def test_revoked_token_marks_the_connection():
    revoked = RefreshError("invalid_grant: Token has been expired or revoked.", {})
    processor, db, api, _, _ = make([], list_error=revoked)

    assert processor.handle(job()) == "failed"

    assert api.errors == [(7, "token_expired_or_revoked")]
    assert db.jobs[1]["status"] == "failed"


def test_permanent_errors_fail_without_marking():
    processor, db, api, _, _ = make([])
    assert processor.handle(job(accounts={})) == "failed"
    assert processor.handle(job(job_id=2, sender_email=" , ")) == "failed"
    assert api.errors == []


def test_unknown_provider_fails_without_marking():
    from worker.jobs import default_provider_factory

    processor, db, api, _, _ = make([])
    processor.provider_factory = default_provider_factory
    assert processor.handle(job(user_provider="yahoo")) == "failed"
    assert "yahoo" in db.jobs[1]["error"] and api.errors == []


def test_dry_run_reads_and_extracts_but_writes_nothing():
    processor, db, api, _, extractor = make(MESSAGES, dry_run=True)

    processor.handle(job(onboarding=True))

    assert extractor.calls == ["m1", "m2", "m3"]
    assert api.create_calls == [] and api.read_confirmed == []
    assert db.processed == {}, "no registra mensajes: la corrida real los procesará"
    assert db.get_last_run(7, SENDER) == LAST_RUN
    assert db.jobs[1]["status"] == "done"


def test_dry_run_returns_what_it_would_create():
    processor, *_ = make(MESSAGES, dry_run=True)
    result = processor.process(job().payload)
    assert [t["source_message_id"] for t in result.would_create] == ["m1", "m2"]


def test_onboarding_confirms_email_read():
    processor, _, api, _, _ = make([], dry_run=False)
    processor.handle(job(onboarding=True))
    assert api.read_confirmed == ["u1"]


def test_messages_before_window_are_ignored():
    old = email("old", "TX:1111:1", minutes_after_last_run=-120)
    processor, db, api, _, extractor = make([old])
    processor.handle(job())
    assert extractor.calls == [] and (7, "old") not in db.processed


def test_api_skipped_duplicates_still_mark_message_done():
    processor, db, api, _, _ = make([email("m1", "TX:1111:50000")])
    api.created[("u1", "m1")] = 555  # ya existía (p. ej. lo creó otra corrida)

    processor.handle(job())

    assert db.processed[(7, "m1")]["status"] == "transaction"
    assert db.processed[(7, "m1")]["transaction_ids"] == []


def test_missing_oauth_or_gemini_config_fails_without_marking():
    from worker.extractors.gemini import GeminiExtractor
    from worker.jobs import default_provider_factory

    processor, db, api, _, _ = make([])
    processor.provider_factory = default_provider_factory  # sin GMAIL_CLIENT_ID en settings
    assert processor.handle(job()) == "failed"
    assert "GMAIL_CLIENT_ID" in db.jobs[1]["error"] and api.errors == []

    processor, db, api, _, _ = make([email("m1", "TX:1111:1")], extractor=GeminiExtractor(api_key=""))
    assert processor.handle(job(attempts=3)) == "failed"
    assert api.errors == []


def test_email_in_other_currency_goes_to_review():
    """D6: la moneda la da la cuenta; si el correo habla de otra (USD en una tarjeta COP), la
    transacción se crea en "Por revisar" (should_verify) en vez de pasar como COP sin más."""
    usd = EmailMessage(id="m9", subject="Compra internacional por USD 45,99", sender="a@banco.co",
                       received_at=LAST_RUN + timedelta(minutes=30), body="TX:1111:45.99")
    cop = email("m10", "TX:2222:120000")
    processor, _, api, _, _ = make([usd, cop])

    processor.handle(job(currencies={"11": "COP", "22": "COP"}))

    sent = {t["source_message_id"]: t for t in api.create_calls[0]}
    assert sent["m9"]["should_verify"] is True
    assert sent["m10"]["should_verify"] is False
    assert "detected_currencies" not in sent["m9"], "no viaja a la API"


def test_usd_email_on_usd_account_is_not_flagged():
    usd = EmailMessage(id="m11", subject="Compra por US$ 20", sender="a@banco.co",
                       received_at=LAST_RUN + timedelta(minutes=30), body="TX:2222:20")
    processor, _, api, _, _ = make([usd])

    processor.handle(job(currencies={"11": "COP", "22": "USD"}))

    assert api.create_calls[0][0]["should_verify"] is False


def test_card_payment_email_is_an_income_of_the_card():
    """El extractor lo lee como gasto ("Pago"); en la tarjeta es una entrada y queda a la espera de
    la cuenta con que se pagó."""
    pago = EmailMessage(id="m12", subject="Pago de Tarjeta de Crédito", sender="a@banco.co",
                        received_at=LAST_RUN + timedelta(minutes=30), body="TX:1111:900")
    compra = email("m13", "TX:1111:50")
    processor, _, api, _, _ = make([pago, compra])

    processor.handle(job(classes={"11": "credit", "22": "deposit"}))

    sent = {t["source_message_id"]: t for t in api.create_calls[0]}
    assert sent["m12"]["expense"] is False and sent["m12"]["card_payment"] is True
    assert sent["m13"]["expense"] is True and "card_payment" not in sent["m13"]


def test_records_model_tokens_per_extracted_email_without_content():
    usage = LlmUsage(model="gemini-test", tokens_in=1200, tokens_out=80)
    processor, db, _, _, _ = make(MESSAGES, extractor=FakeExtractor(usage=usage))

    assert processor.handle(job()) == "done"

    # una fila por correo enviado al modelo; solo usuario, función, modelo y conteos
    assert len(db.llm_usage) == len(MESSAGES)
    assert set(db.llm_usage) == {(job().payload["user_id"], "email_parse", "gemini-test", 1200, 80)}


def test_tokens_are_recorded_even_when_the_extraction_fails():
    usage = LlmUsage(model="gemini-test", tokens_in=10, tokens_out=0)
    extractor = FakeExtractor(fail_for={"m1": ValueError("respuesta inválida")}, usage=usage)
    processor, db, _, _, _ = make(MESSAGES, extractor=extractor)

    processor.handle(job())

    assert len(db.llm_usage) == len(MESSAGES)


def test_dry_run_does_not_write_tokens():
    usage = LlmUsage(model="gemini-test", tokens_in=10, tokens_out=1)
    processor, db, _, _, _ = make(MESSAGES, extractor=FakeExtractor(usage=usage), dry_run=True)

    processor.handle(job())

    assert db.llm_usage == []


def test_a_failing_usage_write_never_fails_the_job():
    usage = LlmUsage(model="gemini-test", tokens_in=10, tokens_out=1)
    processor, db, _, _, _ = make(MESSAGES, extractor=FakeExtractor(usage=usage))

    def boom(**kwargs):
        raise RuntimeError("db down")

    db.record_llm_usage = boom

    assert processor.handle(job()) == "done"


# plan/30, bloque 3: se crean por tandas mientras se lee
def test_creates_in_batches_while_reading():
    messages = [email(f"m{i}", f"TX:1111:{1000 * i}") for i in range(1, 8)]
    processor, db, api, _, _ = make(messages)

    assert processor.handle(job()) == "done"

    assert [len(call) for call in api.create_calls] == [3, 3, 1]
    assert len(api.created) == 7


def test_a_failure_after_a_batch_retries_without_duplicates():
    from google.genai import errors as genai_errors

    overloaded = genai_errors.ServerError(503, {"error": {"code": 503, "message": "overloaded", "status": "UNAVAILABLE"}})
    messages = [email(f"m{i}", f"TX:1111:{1000 * i}") for i in range(1, 6)]
    extractor = FakeExtractor(fail_for={"m4": overloaded})
    processor, db, api, _, _ = make(messages, extractor=extractor)

    assert processor.handle(job()) == "retry"
    assert [len(call) for call in api.create_calls] == [3, 1]     # la tanda de m1–m3 ya está en la API
    assert len(api.created) == 4

    extractor.fail_for.clear()
    assert processor.handle(job(job_id=2, attempts=2)) == "done"
    assert len(api.created) == 5                                  # solo m4: nada duplicado
    assert extractor.calls[-1] == "m4"


# plan/30, D4: la primera lectura trae el mes anterior antes del día 12
@pytest.mark.parametrize("now, expected", [
    (datetime(2026, 11, 11, 15, 0, tzinfo=timezone.utc), datetime(2026, 10, 1, 5, 0, tzinfo=timezone.utc)),
    (datetime(2026, 11, 12, 15, 0, tzinfo=timezone.utc), datetime(2026, 11, 1, 5, 0, tzinfo=timezone.utc)),
    (datetime(2026, 1, 3, 15, 0, tzinfo=timezone.utc), datetime(2025, 12, 1, 5, 0, tzinfo=timezone.utc)),
])
def test_first_read_window(now, expected):
    from worker.jobs import first_read_since
    assert first_read_since(now, "America/Bogota") == expected


# plan/30, bloque 4: la primera lectura anota cuántos correos encontró; las siguientes no lo tocan
def test_first_read_records_how_many_emails_it_found():
    processor, db, _, _, _ = make(MESSAGES)
    db.last_runs.clear()

    assert processor.handle(job()) == "done"
    assert db.first_found == {(7, SENDER): 3}

    assert processor.handle(job(job_id=2)) == "done"
    assert db.first_found == {(7, SENDER): 3}


def test_first_read_with_nothing_found_records_zero():
    processor, db, _, _, _ = make([])
    db.last_runs.clear()
    processor.handle(job())
    assert db.first_found == {(7, SENDER): 0}


def test_dry_run_records_nothing_about_the_first_read():
    processor, db, _, _, _ = make(MESSAGES, dry_run=True)
    db.last_runs.clear()
    processor.handle(job())
    assert db.first_found == {}


def test_bank_that_is_not_official_goes_to_review():
    processor, _, api, _, _ = make([email("m1", "TX:1111:50000")])
    assert processor.handle(job(verify=True)) == "done"
    assert api.create_calls[0][0]["should_verify"] is True


# plan/31, bloque A: el avance del job se publica al listar, después de cada correo y al final
def test_job_progress_is_published_while_reading():
    processor, db, api, _, _ = make(MESSAGES)
    assert processor.handle(job(job_id=5)) == "done"
    steps = db.progress[5]
    assert steps[0] == {"listed": 3, "processed": 0, "created": 0}
    assert [s["processed"] for s in steps[1:4]] == [1, 2, 3]
    assert steps[-1] == {"listed": 3, "processed": 3, "created": len(api.created)}


def test_dry_run_publishes_no_progress():
    processor, db, _, _, _ = make(MESSAGES, dry_run=True)
    processor.handle(job(job_id=5))
    assert db.progress == {}


def test_account_without_digits_takes_the_emails_of_its_bank():
    # plan/32: la única cuenta del banco no tiene dígitos; el correo sin dígitos va ahí sin revisión, el que trae
    # dígitos desconocidos va a revisión con los dígitos para aprenderlos
    processor, _, api, _, _ = make([email("m1", "TX::50000"), email("m2", "TX:9999:20000")])

    processor.handle(job(accounts={}, account_ids=["31"], classes={"31": "deposit"}, currencies={"31": "COP"}))

    sent = {t["source_message_id"]: t for t in api.create_calls[0]}
    assert sent["m1"]["account_id"] == 31 and sent["m1"]["should_verify"] is False
    assert "source_account_hint" not in sent["m1"]
    assert sent["m2"]["account_id"] == 31 and sent["m2"]["should_verify"] is True
    assert sent["m2"]["source_account_hint"] == "9999"


# ---------------------------------------------------------------------------- revisión manual (000057)

REVIEW_SINCE = datetime(2026, 9, 1, 5, 0, tzinfo=timezone.utc)   # 1-sep 00:00 en Bogotá
REVIEW_UNTIL = datetime(2026, 9, 16, 5, 0, tzinfo=timezone.utc)  # fin del 15-sep en Bogotá


def review_email(message_id, body, at):
    return EmailMessage(id=message_id, subject=f"Asunto {message_id}", sender="a@banco.co", received_at=at, body=body)


def review_job(**overrides):
    payload = {"review_id": 42, "since": "2026-09-01T05:00:00Z", "until": "2026-09-16T05:00:00Z"}
    payload.update(overrides)
    return job(**payload)


REVIEW_MESSAGES = [
    review_email("r1", "TX:1111:50000", datetime(2026, 9, 3, 14, 0, tzinfo=timezone.utc)),
    review_email("r2", "TX:9999:20000", datetime(2026, 9, 10, 14, 0, tzinfo=timezone.utc)),
    review_email("r3", "Promoción", datetime(2026, 9, 11, 14, 0, tzinfo=timezone.utc)),
    review_email("late", "TX:1111:7000", REVIEW_UNTIL),  # justo en el límite: fuera (until es exclusivo)
]


def test_review_reads_the_window_and_creates_nothing():
    processor, db, api, provider, _ = make(REVIEW_MESSAGES)

    assert processor.handle(review_job()) == "done"

    assert provider.list_calls[0][1] == REVIEW_SINCE              # sin solape ni last_run
    assert provider.before_calls[0] == REVIEW_UNTIL
    assert api.create_calls == []                                 # nada se crea
    assert db.processed == {}                                     # ni se marca como leído
    assert db.get_last_run(7, SENDER) == LAST_RUN                 # la lectura normal sigue igual
    items = db.review_items[(42, "7:" + SENDER)]
    assert [i["source_message_id"] for i in items] == ["r1", "r2"]
    assert items[0]["account_id"] == 11
    assert items[0]["date"] == datetime(2026, 9, 3, 14, 0, tzinfo=timezone.utc)
    assert items[0]["amount"] == 50000.0 and items[0]["expense"] is True
    assert db.review_finished == [(42, {"listed": 4, "skipped_seen": 0, "extracted": 3, "no_transaction": 1,
                                        "failed_messages": 0}, None)]


def test_review_skips_already_read_messages_unless_reprocess():
    processor, db, _, _, extractor = make(REVIEW_MESSAGES)
    db.processed[(7, "r1")] = {"status": "transaction"}

    processor.handle(review_job())
    assert "r1" not in extractor.calls
    assert db.review_finished[-1][1]["skipped_seen"] == 1

    processor, db, _, _, extractor = make(REVIEW_MESSAGES)
    db.processed[(7, "r1")] = {"status": "transaction"}
    processor.handle(review_job(reprocess=True))
    assert "r1" in extractor.calls
    assert [i["source_message_id"] for i in db.review_items[(42, "7:" + SENDER)]] == ["r1", "r2"]


def test_review_keeps_items_without_account_instead_of_failing():
    processor, db, _, _, _ = make(REVIEW_MESSAGES)
    # 9999 no es de ninguna cuenta y la única candidata es inválida: en la lectura normal sería un fallo del job
    assert processor.handle(review_job(accounts={"1111": "11"}, account_ids=["x"])) == "done"

    items = {i["source_message_id"]: i for i in db.review_items[(42, "7:" + SENDER)]}
    assert items["r1"]["account_id"] == 11
    assert items["r2"]["account_id"] is None      # se muestra como "sin cuenta" y no se puede incorporar


def test_review_retry_starts_from_scratch():
    processor, db, _, _, _ = make(REVIEW_MESSAGES)
    db.review_items[(42, "7:" + SENDER)] = [{"source_message_id": "viejo"}]

    processor.handle(review_job())

    assert "viejo" not in [i["source_message_id"] for i in db.review_items[(42, "7:" + SENDER)]]


def test_review_failed_job_is_counted_in_the_review():
    processor, db, _, _, _ = make([], list_error=RefreshError("invalid_grant"))

    assert processor.handle(review_job()) == "failed"
    assert db.review_finished[0][0] == 42 and db.review_finished[0][1] is None


def test_review_without_window_fails_permanently():
    processor, db, _, _, _ = make(REVIEW_MESSAGES)

    assert processor.handle(review_job(since=None)) == "failed"
    assert db.review_finished[0][1] is None
