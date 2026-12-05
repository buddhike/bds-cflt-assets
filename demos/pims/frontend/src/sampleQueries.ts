// The queries the DuckDB page's carousel offers, so an operator can show what
// the Tableflow tables can do without typing SQL in front of an audience.
//
// They run against the three tables in internal/schema/schema.sql. Two things
// about that data shape them:
//
//   * created_at and updated_at are MySQL's wall clock, so they can be compared
//     with now(). The business times (scheduled_at, appointment_date,
//     check_in_at, check_out_at) are the simulator's clinic clock, which runs
//     ahead of the wall clock while the simulator runs. Never compare those
//     with now() or current_date.
//   * Tableflow decides the Iceberg column types, so a timestamp may arrive as
//     TIMESTAMP or TIMESTAMPTZ. Use only functions that take either.

export type SampleCategory = 'Projections' | 'Aggregates' | 'Joins' | 'Statistics' | 'Trends';

export interface SampleQuery {
  category: SampleCategory;
  /** What the query shows, in plain English, for the audience. */
  title: string;
  /** DuckDB SQL. `{practices}`, `{patients}`, `{appointments}` and `{visits}` stand for the tables' full names. */
  sql: string;
}

const TABLE_NAME = /\{(practices|patients|appointments|visits)\}/g;

/** renderSql puts each table's full name, as `nameOf` gives it, where the query has a placeholder. */
export function renderSql(sql: string, nameOf: (table: string) => string): string {
  return sql.trim().replace(TABLE_NAME, (_, table: string) => nameOf(table));
}

export const SAMPLE_QUERIES: SampleQuery[] = [
  // Projections: choosing columns and rows.
  {
    category: 'Projections',
    title: 'Show the columns of the patients table and the types Iceberg stores them as.',
    sql: `
DESCRIBE {patients};`,
  },
  {
    category: 'Projections',
    title: 'Peek at the first ten patients, with every column.',
    sql: `
SELECT *
FROM {patients}
LIMIT 10;`,
  },
  {
    category: 'Projections',
    title: "List each patient's name, age and home town, newest registrations first.",
    sql: `
SELECT mrn,
       first_name || ' ' || last_name AS patient,
       date_sub('year', date_of_birth, current_date) AS age,
       concat_ws(', ', city, state) AS home
FROM {patients}
ORDER BY created_at DESC
LIMIT 20;`,
  },
  {
    category: 'Projections',
    title: 'Show the ten appointments that changed most recently, straight from MySQL.',
    sql: `
SELECT id, patient_id, provider, scheduled_at, status, updated_at
FROM {appointments}
ORDER BY updated_at DESC
LIMIT 10;`,
  },
  {
    category: 'Projections',
    title: 'Find the patients registered on the Console page, whose record numbers start with MC.',
    sql: `
SELECT mrn, first_name, last_name, date_of_birth, city, created_at
FROM {patients}
WHERE mrn LIKE 'MC%'
ORDER BY created_at DESC;`,
  },
  {
    category: 'Projections',
    title: 'Show the latest emergency visits and why those patients came in.',
    sql: `
SELECT id, patient_id, reason, status, check_in_at, check_out_at
FROM {visits}
WHERE visit_type = 'EMERGENCY'
ORDER BY check_in_at DESC
LIMIT 15;`,
  },
  {
    category: 'Projections',
    title: 'Show who is being seen right now: visits still in progress, longest first.',
    sql: `
SELECT id, patient_id, visit_type, provider, department, reason, check_in_at
FROM {visits}
WHERE status = 'IN_PROGRESS'
ORDER BY check_in_at;`,
  },
  {
    category: 'Projections',
    title: 'List cancelled appointments and what they were for, most recent first.',
    sql: `
SELECT id, patient_id, provider, department, reason, scheduled_at
FROM {appointments}
WHERE status = 'CANCELLED'
ORDER BY updated_at DESC
LIMIT 20;`,
  },
  {
    category: 'Projections',
    title: 'Find patients with no email address on file, so the clinic can ring them instead.',
    sql: `
SELECT mrn, first_name, last_name, phone, city
FROM {patients}
WHERE email IS NULL
ORDER BY last_name
LIMIT 25;`,
  },
  {
    category: 'Projections',
    title: "Search appointment reasons for the word 'pain', ignoring capital letters.",
    sql: `
SELECT department, reason, scheduled_at, status
FROM {appointments}
WHERE reason ILIKE '%pain%'
ORDER BY scheduled_at DESC
LIMIT 20;`,
  },
  {
    category: 'Projections',
    title: 'Pull ten patients at random, for a quick spot check.',
    sql: `
SELECT mrn, first_name, last_name, sex, date_of_birth, city
FROM {patients}
USING SAMPLE 10 ROWS;`,
  },

  // Aggregates: counting and summing groups of rows.
  {
    category: 'Aggregates',
    title: 'Count the rows in each table and see how many seconds ago each one last changed.',
    sql: `
SELECT table_name, count(*) AS row_count, max(updated_at) AS latest_change,
       round(epoch(now()) - epoch(max(updated_at))) AS seconds_ago
FROM (SELECT 'patients' AS table_name, updated_at FROM {patients}
      UNION ALL SELECT 'appointments', updated_at FROM {appointments}
      UNION ALL SELECT 'visits', updated_at FROM {visits})
GROUP BY table_name;`,
  },
  {
    category: 'Aggregates',
    title: "Break patients down by sex, with each group's share of the total.",
    sql: `
SELECT sex,
       count(*) AS patients,
       round(100.0 * count(*) / sum(count(*)) OVER (), 1) AS percent
FROM {patients}
GROUP BY sex
ORDER BY patients DESC;`,
  },
  {
    category: 'Aggregates',
    title: 'Count appointments in each status: scheduled, checked in, completed, cancelled or no-show.',
    sql: `
SELECT status, count(*) AS appointments
FROM {appointments}
GROUP BY status
ORDER BY appointments DESC;`,
  },
  {
    category: 'Aggregates',
    title: 'Rank departments by appointments booked, with the average slot length and the hours booked.',
    sql: `
SELECT department,
       count(*) AS appointments,
       round(avg(duration_minutes), 1) AS avg_minutes,
       round(sum(duration_minutes) / 60.0, 1) AS booked_hours
FROM {appointments}
GROUP BY department
ORDER BY appointments DESC;`,
  },
  {
    category: 'Aggregates',
    title: 'See how busy each provider is: appointments booked and the number of different patients.',
    sql: `
SELECT provider, department,
       count(*) AS appointments,
       count(DISTINCT patient_id) AS patients
FROM {appointments}
GROUP BY provider, department
ORDER BY appointments DESC;`,
  },
  {
    category: 'Aggregates',
    title: 'Count visits by type, and how many of each are finished or still in progress.',
    sql: `
SELECT visit_type,
       count(*) AS visits,
       count(*) FILTER (WHERE status = 'COMPLETED') AS completed,
       count(*) FILTER (WHERE status = 'IN_PROGRESS') AS in_progress
FROM {visits}
GROUP BY visit_type
ORDER BY visits DESC;`,
  },
  {
    category: 'Aggregates',
    title: 'Find the ten most common reasons for booking an appointment.',
    sql: `
SELECT reason, count(*) AS appointments
FROM {appointments}
GROUP BY reason
ORDER BY appointments DESC
LIMIT 10;`,
  },
  {
    category: 'Aggregates',
    title: 'Find the ten most common diagnoses recorded when visits finish.',
    sql: `
SELECT diagnosis_code, count(*) AS visits
FROM {visits}
WHERE diagnosis_code IS NOT NULL
GROUP BY diagnosis_code
ORDER BY visits DESC
LIMIT 10;`,
  },
  {
    category: 'Aggregates',
    title: 'See which states patients come from, top ten.',
    sql: `
SELECT state, count(*) AS patients
FROM {patients}
GROUP BY state
ORDER BY patients DESC
LIMIT 10;`,
  },
  {
    category: 'Aggregates',
    title: 'Group patients into age bands and count each band.',
    sql: `
SELECT CASE WHEN age < 18 THEN 'Under 18'
            WHEN age < 40 THEN '18 to 39'
            WHEN age < 65 THEN '40 to 64'
            ELSE '65 and over' END AS age_band,
       count(*) AS patients
FROM (SELECT date_sub('year', date_of_birth, current_date) AS age FROM {patients})
GROUP BY age_band
ORDER BY min(age);`,
  },
  {
    category: 'Aggregates',
    title: 'Turn visits into a cross-tab: a row per department and a column per visit type.',
    sql: `
PIVOT {visits}
ON visit_type
USING count(*)
GROUP BY department;`,
  },
  {
    category: 'Aggregates',
    title: "Compare each provider's cancellation and no-show rates.",
    sql: `
SELECT provider,
       count(*) AS appointments,
       round(100.0 * count(*) FILTER (WHERE status = 'CANCELLED') / count(*), 1) AS cancelled_pct,
       round(100.0 * count(*) FILTER (WHERE status = 'NO_SHOW') / count(*), 1) AS no_show_pct
FROM {appointments}
GROUP BY provider
ORDER BY no_show_pct DESC;`,
  },

  // Joins: combining the tables.
  {
    category: 'Joins',
    title: "Show each appointment next to the patient's name.",
    sql: `
SELECT a.id, p.first_name || ' ' || p.last_name AS patient,
       a.provider, a.department, a.scheduled_at, a.status
FROM {appointments} a
JOIN {patients} p ON p.id = a.patient_id
ORDER BY a.scheduled_at DESC
LIMIT 20;`,
  },
  {
    category: 'Joins',
    title: 'Find the ten patients with the most appointments.',
    sql: `
SELECT p.mrn, p.first_name, p.last_name, count(*) AS appointments
FROM {patients} p
JOIN {appointments} a ON a.patient_id = p.id
GROUP BY p.id, p.mrn, p.first_name, p.last_name
ORDER BY appointments DESC
LIMIT 10;`,
  },
  {
    category: 'Joins',
    title: 'Show the latest visits with the name of the patient who came in.',
    sql: `
SELECT v.id, p.first_name || ' ' || p.last_name AS patient,
       v.visit_type, v.department, v.reason, v.status, v.check_in_at
FROM {visits} v
JOIN {patients} p ON p.id = v.patient_id
ORDER BY v.check_in_at DESC
LIMIT 20;`,
  },
  {
    category: 'Joins',
    title: 'For booked visits, show how many minutes after the booked time the patient checked in.',
    sql: `
SELECT a.id AS appointment, a.provider, a.scheduled_at, v.check_in_at,
       date_diff('minute', a.scheduled_at, v.check_in_at) AS minutes_after_booked
FROM {appointments} a
JOIN {visits} v ON v.appointment_id = a.id
ORDER BY a.scheduled_at DESC
LIMIT 20;`,
  },
  {
    category: 'Joins',
    title: 'Find appointments that never became a visit, and count them by status.',
    sql: `
SELECT a.status, count(*) AS appointments
FROM {appointments} a
ANTI JOIN {visits} v ON v.appointment_id = a.id
GROUP BY a.status
ORDER BY appointments DESC;`,
  },
  {
    category: 'Joins',
    title: 'List the walk-in and emergency patients, who had no appointment, with their ages.',
    sql: `
SELECT v.visit_type, p.first_name || ' ' || p.last_name AS patient,
       date_sub('year', p.date_of_birth, current_date) AS age,
       v.reason, v.check_in_at
FROM {visits} v
JOIN {patients} p ON p.id = v.patient_id
WHERE v.appointment_id IS NULL
ORDER BY v.check_in_at DESC
LIMIT 20;`,
  },
  {
    category: 'Joins',
    title: 'Find registered patients who have never booked an appointment.',
    sql: `
SELECT p.mrn, p.first_name, p.last_name, p.created_at
FROM {patients} p
LEFT JOIN {appointments} a ON a.patient_id = p.id
WHERE a.id IS NULL
ORDER BY p.created_at DESC
LIMIT 20;`,
  },
  {
    category: 'Joins',
    title: 'Find patients who have visited more than once, with their visit counts.',
    sql: `
SELECT p.mrn, p.first_name, p.last_name,
       count(*) AS visits, max(v.check_in_at) AS last_visit
FROM {patients} p
JOIN {visits} v ON v.patient_id = p.id
GROUP BY p.id, p.mrn, p.first_name, p.last_name
HAVING count(*) > 1
ORDER BY visits DESC
LIMIT 20;`,
  },
  {
    category: 'Joins',
    title: "Count each department's visits by patient age group: children, adults and seniors.",
    sql: `
SELECT v.department,
       count(*) AS visits,
       count(*) FILTER (WHERE p.age < 18) AS children,
       count(*) FILTER (WHERE p.age BETWEEN 18 AND 64) AS adults,
       count(*) FILTER (WHERE p.age >= 65) AS seniors
FROM {visits} v
JOIN (SELECT id, date_sub('year', date_of_birth, current_date) AS age
      FROM {patients}) p ON p.id = v.patient_id
GROUP BY v.department
ORDER BY visits DESC;`,
  },
  {
    category: 'Joins',
    title: "Follow patients through the clinic: who they are, what they booked and how the visit went.",
    sql: `
SELECT p.mrn, p.last_name, a.scheduled_at AS booked_for, a.reason,
       v.check_in_at, v.check_out_at, v.diagnosis_code
FROM {patients} p
JOIN {appointments} a ON a.patient_id = p.id
JOIN {visits} v ON v.appointment_id = a.id
WHERE v.status = 'COMPLETED'
ORDER BY v.check_out_at DESC
LIMIT 15;`,
  },
  {
    category: 'Joins',
    title: 'Turn diagnosis codes into plain names, using a small lookup table written inline.',
    sql: `
WITH names(code, name) AS (VALUES
  ('I10', 'High blood pressure'), ('E11.9', 'Type 2 diabetes'),
  ('J06.9', 'Upper respiratory infection'), ('M54.5', 'Low back pain'),
  ('J45.909', 'Asthma'), ('L30.9', 'Dermatitis'), ('S93.401A', 'Ankle sprain'),
  ('R50.9', 'Fever'), ('Z00.00', 'General check-up'), ('Z23', 'Vaccination'),
  ('N39.0', 'Urinary tract infection'), ('K21.9', 'Acid reflux'))
SELECT n.name AS diagnosis, v.diagnosis_code, count(*) AS visits
FROM {visits} v
JOIN names n ON n.code = v.diagnosis_code
GROUP BY n.name, v.diagnosis_code
ORDER BY visits DESC;`,
  },
  {
    category: 'Joins',
    title: "Of the appointments already due, show what share of each provider's patients turned up.",
    sql: `
SELECT a.provider,
       count(*) AS due,
       count(v.id) AS turned_up,
       round(100.0 * count(v.id) / count(*), 1) AS turned_up_pct
FROM {appointments} a
LEFT JOIN {visits} v ON v.appointment_id = a.id
WHERE a.status IN ('CHECKED_IN', 'COMPLETED', 'NO_SHOW')
GROUP BY a.provider
ORDER BY turned_up_pct DESC;`,
  },

  // Statistics: distributions, spread and relationships.
  {
    category: 'Statistics',
    title: 'Profile every column of the patients table in one go: type, range, unique values and gaps.',
    sql: `
SUMMARIZE {patients};`,
  },
  {
    category: 'Statistics',
    title: 'Measure how long visits last, by type: average, median, 90th percentile and longest, in minutes.',
    sql: `
SELECT visit_type,
       count(*) AS visits,
       round(avg(minutes), 1) AS average,
       median(minutes) AS median,
       quantile_cont(minutes, 0.9) AS p90,
       max(minutes) AS longest
FROM (SELECT visit_type, date_diff('minute', check_in_at, check_out_at) AS minutes
      FROM {visits} WHERE status = 'COMPLETED')
GROUP BY visit_type;`,
  },
  {
    category: 'Statistics',
    title: 'Describe the ages of all patients: average, median, spread, youngest and oldest.',
    sql: `
WITH ages AS (
  SELECT date_sub('year', date_of_birth, current_date) AS age FROM {patients})
SELECT count(*) AS patients,
       round(avg(age), 1) AS average,
       median(age) AS median,
       round(stddev_samp(age), 1) AS std_dev,
       min(age) AS youngest,
       max(age) AS oldest
FROM ages;`,
  },
  {
    category: 'Statistics',
    title: 'Draw a histogram of patient ages in ten-year bands, using bars made of text.',
    sql: `
SELECT age // 10 * 10 AS age_from,
       count(*) AS patients,
       bar(count(*), 0, max(count(*)) OVER (), 40) AS chart
FROM (SELECT date_sub('year', date_of_birth, current_date) AS age FROM {patients})
GROUP BY age_from
ORDER BY age_from;`,
  },
  {
    category: 'Statistics',
    title: 'Test whether longer bookings lead to longer visits: correlation and a best-fit line.',
    sql: `
SELECT count(*) AS visits,
       round(corr(a.duration_minutes, v.minutes), 3) AS correlation,
       round(regr_slope(v.minutes, a.duration_minutes), 2) AS slope,
       round(regr_intercept(v.minutes, a.duration_minutes), 1) AS intercept,
       round(regr_r2(v.minutes, a.duration_minutes), 3) AS r_squared
FROM {appointments} a
JOIN (SELECT appointment_id, date_diff('minute', check_in_at, check_out_at) AS minutes
      FROM {visits} WHERE status = 'COMPLETED') v ON v.appointment_id = a.id;`,
  },
  {
    category: 'Statistics',
    title: 'Measure the gap between booked time and check-in: median, 90th and 99th percentile, worst case.',
    sql: `
SELECT count(*) AS visits,
       median(gap) AS median_minutes,
       quantile_cont(gap, 0.9) AS p90_minutes,
       quantile_cont(gap, 0.99) AS p99_minutes,
       max(gap) AS worst_minutes
FROM (SELECT date_diff('minute', a.scheduled_at, v.check_in_at) AS gap
      FROM {appointments} a
      JOIN {visits} v ON v.appointment_id = a.id);`,
  },
  {
    category: 'Statistics',
    title: 'Find the most common reason for an appointment in each department.',
    sql: `
SELECT department,
       mode(reason) AS most_common_reason,
       count(*) AS appointments
FROM {appointments}
GROUP BY department
ORDER BY appointments DESC;`,
  },
  {
    category: 'Statistics',
    title: 'Count distinct last names exactly, then with the fast approximate method.',
    sql: `
SELECT count(*) AS patients,
       count(DISTINCT last_name) AS last_names_exact,
       approx_count_distinct(last_name) AS last_names_estimated
FROM {patients};`,
  },
  {
    category: 'Statistics',
    title: "Check how steady each provider's workload is: appointments a day, and how much that varies.",
    sql: `
SELECT provider,
       count(*) AS days,
       round(avg(n), 1) AS avg_per_day,
       round(stddev_samp(n), 1) AS std_dev,
       max(n) AS busiest_day
FROM (SELECT provider, appointment_date, count(*) AS n
      FROM {appointments} GROUP BY provider, appointment_date)
GROUP BY provider
ORDER BY std_dev DESC;`,
  },
  {
    category: 'Statistics',
    title: 'Spot unusually long visits: rank them by how many standard deviations they are above the average.',
    sql: `
WITH done AS (
  SELECT id, provider, department,
         date_diff('minute', check_in_at, check_out_at) AS minutes
  FROM {visits} WHERE status = 'COMPLETED')
SELECT id, provider, department, minutes,
       round((minutes - avg(minutes) OVER ()) / stddev_samp(minutes) OVER (), 1) AS z_score
FROM done
ORDER BY z_score DESC
LIMIT 20;`,
  },

  // Trends: change over time, and ranking within a group.
  {
    category: 'Trends',
    title: 'Find the busiest hours of the day for appointments, drawn as a bar chart.',
    sql: `
SELECT hour(scheduled_at) AS hour_of_day,
       count(*) AS appointments,
       bar(count(*), 0, max(count(*)) OVER (), 40) AS chart
FROM {appointments}
GROUP BY hour_of_day
ORDER BY hour_of_day;`,
  },
  {
    category: 'Trends',
    title: 'Track appointments per day with a seven-day moving average and a running total.',
    sql: `
SELECT appointment_date,
       count(*) AS appointments,
       round(avg(count(*)) OVER (ORDER BY appointment_date ROWS 6 PRECEDING), 1) AS moving_avg_7d,
       sum(count(*)) OVER (ORDER BY appointment_date) AS running_total
FROM {appointments}
GROUP BY appointment_date
ORDER BY appointment_date DESC
LIMIT 14;`,
  },
  {
    category: 'Trends',
    title: 'Watch changes arrive: rows updated in each table per minute, latest minute first.',
    sql: `
SELECT date_trunc('minute', updated_at) AS minute_start,
       count(*) FILTER (WHERE source = 'patients') AS patients,
       count(*) FILTER (WHERE source = 'appointments') AS appointments,
       count(*) FILTER (WHERE source = 'visits') AS visits
FROM (SELECT 'patients' AS source, updated_at FROM {patients}
      UNION ALL SELECT 'appointments', updated_at FROM {appointments}
      UNION ALL SELECT 'visits', updated_at FROM {visits})
GROUP BY minute_start
ORDER BY minute_start DESC
LIMIT 15;`,
  },
  {
    category: 'Trends',
    title: "Find each patient's most recent appointment.",
    sql: `
SELECT patient_id, scheduled_at, provider, department, status
FROM {appointments}
QUALIFY row_number() OVER (PARTITION BY patient_id ORDER BY scheduled_at DESC) = 1
ORDER BY scheduled_at DESC
LIMIT 20;`,
  },
  {
    category: 'Trends',
    title: 'Rank the providers in each department by how many appointments they have.',
    sql: `
SELECT department, provider,
       count(*) AS appointments,
       rank() OVER (PARTITION BY department ORDER BY count(*) DESC) AS rank_in_department
FROM {appointments}
GROUP BY department, provider
ORDER BY department, rank_in_department;`,
  },
];
