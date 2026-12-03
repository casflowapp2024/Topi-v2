-- Lectura manual de correos por rango de fechas desde el panel admin, con revisión antes de incorporar.
-- El admin elige días (en la zona del usuario) y cuentas; la API encola jobs con `since`/`until` en UTC y
-- `review_id`. El worker lee y extrae pero no crea transacciones ni toca processed_emails ni email_sync_state:
-- deja los candidatos en email_review_items. El admin elige cuáles entran; la API los crea por el mismo camino
-- que el worker (idempotente por source_message_id). Solo con el consentimiento de la persona (Política §4).
CREATE TABLE email_reviews (
  id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  user_id         VARCHAR(255) NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  admin_id        VARCHAR(255) NOT NULL,
  from_day        DATE NOT NULL,
  to_day          DATE NOT NULL,
  since           TIMESTAMPTZ NOT NULL,  -- inicio de from_day en la zona del usuario
  until           TIMESTAMPTZ NOT NULL,  -- inicio del día siguiente a to_day (exclusivo)
  reprocess       BOOLEAN NOT NULL DEFAULT false,
  consent_note    VARCHAR(300) NOT NULL, -- cómo pidió la persona la revisión (soporte)
  status          VARCHAR(20) NOT NULL DEFAULT 'reading'
                  CHECK (status IN ('reading', 'ready', 'applying', 'applied', 'discarded', 'failed', 'expired')),
  jobs_total      INT NOT NULL DEFAULT 0,
  jobs_done       INT NOT NULL DEFAULT 0,
  jobs_failed     INT NOT NULL DEFAULT 0,
  -- conteos de la lectura (suma de los jobs): listados, ya leídos antes, extraídos, sin movimiento, con error
  listed          INT NOT NULL DEFAULT 0,
  skipped_seen    INT NOT NULL DEFAULT 0,
  extracted       INT NOT NULL DEFAULT 0,
  no_transaction  INT NOT NULL DEFAULT 0,
  failed_messages INT NOT NULL DEFAULT 0,
  -- resultado de incorporar
  approved        INT,
  created         INT,
  skipped         INT,
  last_error      TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at      TIMESTAMPTZ,
  CHECK (from_day <= to_day AND since < until)
);
CREATE INDEX email_reviews_user ON email_reviews (user_id, created_at DESC);

-- Candidatos de una revisión. Se borran al incorporar o descartar, y a los 7 días (cleanup del worker).
-- job_key = "<email_id>:<sender_email>": un reintento del job borra sus ítems y los vuelve a escribir.
CREATE TABLE email_review_items (
  id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  review_id           BIGINT NOT NULL REFERENCES email_reviews (id) ON DELETE CASCADE,
  job_key             VARCHAR(600) NOT NULL,
  account_id          BIGINT,            -- NULL: no se pudo saber la cuenta (no se puede incorporar)
  description         VARCHAR(500) NOT NULL,
  expense             BOOLEAN NOT NULL,
  amount              NUMERIC(20, 4) NOT NULL,
  date                TIMESTAMPTZ NOT NULL,
  should_verify       BOOLEAN NOT NULL DEFAULT false,
  card_payment        BOOLEAN NOT NULL DEFAULT false,
  source_message_id   VARCHAR(512) NOT NULL,
  source_account_hint VARCHAR(8),
  created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX email_review_items_review ON email_review_items (review_id, job_key);
