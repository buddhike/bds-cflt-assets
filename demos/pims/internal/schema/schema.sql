-- PIMS schema. Every statement is idempotent so installation can be retried.
--
-- Conventions:
--   * Every table has a primary key: Debezium uses it as the Kafka record
--     key and Tableflow's upsert mode requires one.
--   * created_at / updated_at are DATETIME(3) set by MySQL (server time zone
--     is UTC).
--   * Business times (scheduled_at, check_in_at, ...) come from the
--     simulator's clock, not the wall clock.

CREATE TABLE IF NOT EXISTS practices (
  id         BIGINT       NOT NULL COMMENT 'Fixed by the clinic roster, not generated',
  name       VARCHAR(100) NOT NULL,
  city       VARCHAR(100) NOT NULL,
  timezone   VARCHAR(64)  NOT NULL COMMENT 'IANA name, business times are this practice''s wall clock',
  opened_at  DATE         NOT NULL,
  created_at DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uq_practices_name (name)
);

CREATE TABLE IF NOT EXISTS patients (
  id             BIGINT       NOT NULL AUTO_INCREMENT,
  practice_id    BIGINT       NOT NULL COMMENT 'The practice the patient is registered at',
  mrn            VARCHAR(16)  NOT NULL COMMENT 'Medical record number',
  first_name     VARCHAR(100) NOT NULL,
  last_name      VARCHAR(100) NOT NULL,
  date_of_birth  DATE         NOT NULL,
  sex            VARCHAR(1)   NOT NULL,
  phone          VARCHAR(32)  NULL,
  email          VARCHAR(255) NULL,
  address_line   VARCHAR(255) NULL,
  city           VARCHAR(100) NULL,
  state          VARCHAR(64)  NULL,
  postcode       VARCHAR(16)  NULL,
  created_at     DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at     DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uq_patients_mrn (mrn),
  KEY ix_patients_updated_at (updated_at),
  CONSTRAINT fk_patients_practice FOREIGN KEY (practice_id) REFERENCES practices (id),
  CONSTRAINT ck_patients_sex CHECK (sex IN ('F', 'M', 'X'))
);

CREATE TABLE IF NOT EXISTS appointments (
  id               BIGINT       NOT NULL AUTO_INCREMENT,
  patient_id       BIGINT       NOT NULL,
  practice_id      BIGINT       NOT NULL COMMENT 'The practice of the provider',
  provider         VARCHAR(100) NOT NULL,
  department       VARCHAR(64)  NOT NULL,
  scheduled_at     DATETIME     NOT NULL,
  appointment_date DATE         NOT NULL,
  duration_minutes SMALLINT     NOT NULL,
  reason           VARCHAR(255) NULL,
  appointment_type VARCHAR(16)  NOT NULL DEFAULT 'FOLLOW_UP',
  status           VARCHAR(16)  NOT NULL DEFAULT 'SCHEDULED',
  reminder_sent_at    DATETIME  NULL COMMENT 'Clinic clock, NULL until a reminder is sent',
  confirmation_status VARCHAR(24) NOT NULL DEFAULT 'PENDING',
  confirmed_at        DATETIME  NULL COMMENT 'Clinic clock, set when the patient confirms',
  created_at       DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- Backstop for the simulator's rule: one appointment per patient per day.
  UNIQUE KEY uq_appointments_patient_day (patient_id, appointment_date),
  -- A provider cannot be double booked.
  UNIQUE KEY uq_appointments_provider_slot (provider, scheduled_at),
  KEY ix_appointments_status_scheduled (status, scheduled_at),
  KEY ix_appointments_practice_scheduled (practice_id, scheduled_at),
  KEY ix_appointments_updated_at (updated_at),
  CONSTRAINT fk_appointments_patient FOREIGN KEY (patient_id) REFERENCES patients (id),
  CONSTRAINT fk_appointments_practice FOREIGN KEY (practice_id) REFERENCES practices (id),
  CONSTRAINT ck_appointments_date CHECK (appointment_date = DATE(scheduled_at)),
  CONSTRAINT ck_appointments_status CHECK (status IN ('SCHEDULED', 'CHECKED_IN', 'COMPLETED', 'CANCELLED', 'NO_SHOW')),
  CONSTRAINT ck_appointments_type CHECK (appointment_type IN ('NEW_PATIENT', 'FOLLOW_UP', 'ANNUAL', 'URGENT', 'TELEHEALTH')),
  CONSTRAINT ck_appointments_confirmation CHECK (confirmation_status IN ('PENDING', 'CONFIRMED', 'CANCELLED_BY_PATIENT'))
);

CREATE TABLE IF NOT EXISTS visits (
  id             BIGINT       NOT NULL AUTO_INCREMENT,
  patient_id     BIGINT       NOT NULL,
  practice_id    BIGINT       NOT NULL COMMENT 'Where the visit took place',
  appointment_id BIGINT       NULL COMMENT 'NULL for walk-in visits',
  visit_type     VARCHAR(16)  NOT NULL,
  provider       VARCHAR(100) NOT NULL,
  department     VARCHAR(64)  NOT NULL,
  reason         VARCHAR(255) NULL,
  status         VARCHAR(16)  NOT NULL DEFAULT 'IN_PROGRESS',
  check_in_at    DATETIME     NOT NULL,
  check_out_at   DATETIME     NULL,
  diagnosis_code VARCHAR(16)  NULL,
  created_at     DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at     DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- An appointment results in at most one visit.
  UNIQUE KEY uq_visits_appointment (appointment_id),
  KEY ix_visits_status (status),
  KEY ix_visits_updated_at (updated_at),
  CONSTRAINT fk_visits_patient FOREIGN KEY (patient_id) REFERENCES patients (id),
  CONSTRAINT fk_visits_practice FOREIGN KEY (practice_id) REFERENCES practices (id),
  CONSTRAINT fk_visits_appointment FOREIGN KEY (appointment_id) REFERENCES appointments (id),
  CONSTRAINT ck_visits_type CHECK (visit_type IN ('SCHEDULED', 'WALK_IN', 'EMERGENCY')),
  CONSTRAINT ck_visits_status CHECK (status IN ('IN_PROGRESS', 'COMPLETED')),
  CONSTRAINT ck_visits_checkout CHECK (check_out_at IS NULL OR check_out_at >= check_in_at)
);
