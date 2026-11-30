# Especificación: Transaction Execution API

Qué hace el servicio y con qué reglas. El contrato formal (esquemas, códigos y ejemplos) está en [`../api/openapi.yaml`](../api/openapi.yaml); el porqué de las decisiones, en [`technical-decisions.md`](technical-decisions.md).

Fuente: el enunciado del *Backend Challenge — Transaction Execution API* de Spin. Todo lo que no está en el enunciado se marca como **extensión** (§9).

## 1. Contexto y alcance

El servicio recibe solicitudes de transacciones financieras (`CREDIT` / `DEBIT`), aplica las reglas de negocio, las ejecuta contra un **proveedor externo** (que es quien valida y gestiona saldos y bloqueos), persiste el resultado y permite consultarlas. Se esperan millones de transacciones diarias.

**Dentro del alcance:** `POST /transactions`, `GET /transactions`, reglas de negocio, cliente del proveedor con resiliencia, persistencia, mock del proveedor y tests.

**Fuera del alcance:** gestión de cuentas y saldos (la hace el proveedor), autenticación y autorización, idempotencia propia (`Idempotency-Key`), conciliación automática (los `UNKNOWN` se concilian a mano) y multi-moneda.

## 2. Supuestos

Donde el enunciado no es explícito:

| # | Supuesto | Razón |
|---|---|---|
| A-01 | `description` es **opcional** (máx. 255 caracteres). Los otros cuatro campos son requeridos. En la respuesta `description` siempre aparece (`null` si no se envió). | El reto la muestra en el ejemplo, pero no la marca como obligatoria. |
| A-02 | "Monto mayor a $1.00": `1.00` se rechaza; `1.01` se acepta. | "Rechazar si el monto es menor o igual". |
| A-03 | "No pueden exceder $10,000.00": `10,000.00` se acepta; `10,000.01` se rechaza. | Significado literal de "exceder". |
| A-04 | Una moneda distinta de `MXN` (incluido `mxn`) es un 422; `currency` ausente o vacía es un 400. | La comparación es exacta. |
| A-05 | Un rechazo del proveedor **no es un error del servicio**: la transacción se crea y se responde 201 con `status=REJECTED`. | "Retornar la transacción creada con su estado". |
| A-06 | `createdAt` lo asigna este servicio al recibir la solicitud (UTC, RFC 3339, precisión de microsegundos). | El reto no dice de dónde sale. |
| A-07 | `GET /transactions` devuelve `{data, page, limit, hasNext}`. | Permite paginar sin un `COUNT(*)` costoso. |
| A-08 | Un monto con más de 2 decimales es un 400, aunque los sobrantes sean ceros (`10.000`). | No es representable como MXN; regla simple. |
| A-09 | Un `accountId` con espacios al inicio o al final es un 400; no se recorta. | No alterar en silencio el identificador que se envía al proveedor. |
| A-10 | El proveedor solo **confirma** un resultado cuando el HTTP y el cuerpo concuerdan: 2xx con `APPROVED`, o 4xx/5xx con `REJECTED`. Cualquier otra combinación es **incierta**. | Ante contradicción nunca se asume que no hubo ejecución. |
| A-11 | Todo lo que se guarda debe poder guardarse en PostgreSQL: el body debe ser UTF-8 válido, `accountId` no admite caracteres de control y `description` no admite NUL. Es un 400 y se detecta **antes** de llamar al proveedor. | Si fallara en el `INSERT`, el proveedor ya habría movido el dinero sin registro local. |

Las longitudes se cuentan en caracteres Unicode, no en bytes.

## 3. Requisitos funcionales

| ID | Requisito | Criterio de aceptación |
|---|---|---|
| FR-01 | `POST /transactions` acepta `accountId, type, amount, currency, description`, con `type ∈ {CREDIT, DEBIT}`. | Formato de §5.1 validado; body inválido → 400. |
| FR-02 | Flujo: validar formato → reglas de negocio → proveedor → persistir → responder. | El orden se comprueba en los tests del caso de uso. |
| FR-03 | Monto mínimo: `amount > 1.00`. | 1.00 se rechaza; 1.01 se acepta; 0 y negativos se rechazan. |
| FR-04 | `DEBIT ≤ 10,000.00` por operación; `CREDIT` sin límite. | DEBIT 10,000.00 se acepta; DEBIT 10,000.01 se rechaza; CREDIT 10,000,000.00 se acepta. |
| FR-05 | Solo `MXN`. | `USD`, `mxn` y `EUR` se rechazan. |
| FR-06 | Las reglas se evalúan **antes** de llamar al proveedor. Si se viola alguna, no se ejecuta y se devuelve un error descriptivo. | **0 llamadas** al proveedor, nada persistido y **todas** las violaciones en la respuesta. |
| FR-07 | Se llama a `POST /provider/v1/execute` con `accountId, type, amount, currency`. | El JSON enviado tiene **exactamente 4 campos** (sin `description`). |
| FR-08 | Se persiste la transacción con el resultado del proveedor, incluido el saldo (`balance` → `balanceAfter`). | Round-trip contra PostgreSQL real y test del caso de uso. |
| FR-09 | La respuesta incluye `id, accountId, type, amount, currency, description, status, providerTransactionId, balanceAfter, createdAt`. | Los 10 campos siempre presentes (los anulables como `null`). |
| FR-10 | `GET /transactions` con filtros opcionales `accountId, status, type` y paginación `page, limit`. | Filtros combinables (incluido `status=UNKNOWN`), orden estable y `hasNext` correcto. |
| FR-11 | Se manejan la respuesta exitosa (200) y la fallida (4xx–5xx) del proveedor, y el resultado queda en la transacción persistida. | Cada fila P-01…P-13 de §6.3 produce el estado, el `failureCode` y el HTTP indicados. |
| FR-12 | Entregables: repositorio Git, README (ejecución, decisiones, nota de IA) y tests unitarios. | — |
| FR-13 | Mock del proveedor tal como lo define el reto, sin agregar nada al contrato. | Un solo endpoint, cuerpos idénticos a los del reto. |

**No funcionales:**

| ID | Requisito |
|---|---|
| NFR-01 | Alto volumen: servicio stateless, índices acordes a las consultas, sin `COUNT(*)` y pool configurable. |
| NFR-02 | Resiliencia ante el proveedor: timeout de conexión y por intento, clasificación de errores según §6.3, reintento solo ante fallo de conexión, sin seguir redirecciones y circuit breaker. |
| NFR-03 | Observabilidad: logs JSON con `request_id`, `transaction_id` y `provider_transaction_id`; `/healthz` y `/readyz`. No se loguea `description` ni cuerpos completos. |
| NFR-04 | Hardening: body ≤ 1 MiB, decode estricto, timeouts del servidor, contenedor sin root y apagado ordenado que espera a los requests en curso. |
| NFR-05 | Calidad: lint limpio, tests con `-race`, `govulncheck` y cobertura ≥ 90 % en `domain` y `application`. |

## 4. Reglas de negocio

Se evalúan en el dominio (`Policy`), después del formato y antes del proveedor. Se reportan **todas** a la vez en un 422.

| Código | Req. | Se viola cuando | `field` |
|---|---|---|---|
| `AMOUNT_BELOW_MINIMUM` | FR-03 | `amount ≤ 1.00` | `amount` |
| `DEBIT_LIMIT_EXCEEDED` | FR-04 | `type = DEBIT` y `amount > 10,000.00` | `amount` |
| `UNSUPPORTED_CURRENCY` | FR-05 | `currency ≠ "MXN"` (exacto) | `currency` |

Los límites son campos configurables de `Policy`, no `CHECK` de la base de datos.

## 5. Contratos

### 5.1 `POST /transactions`

**Formato (→ 400 `INVALID_REQUEST`):**

| Campo | Regla |
|---|---|
| `accountId` | Requerido. String de 1–64 caracteres, sin espacios al inicio ni al final (A-09) y sin caracteres de control (A-11). |
| `type` | Requerido. Exactamente `CREDIT` o `DEBIT`. |
| `amount` | Requerido. Número JSON (no string ni `null`), sin exponente, ≤ 2 decimales (A-08) y representable en centavos `int64`. |
| `currency` | Requerido. String no vacío. |
| `description` | Opcional. ≤ 255 caracteres, sin NUL (A-11). Se permiten saltos de línea. |
| Body | Se rechazan JSON malformado, UTF-8 inválido, claves desconocidas, más de un valor JSON y bodies de más de 1 MiB. Las claves se leen como `encoding/json`: sin distinguir mayúsculas (`Currency` vale como `currency`) y, si una clave se repite, gana la última. |

**Respuesta** (201, ejemplo del reto):

```json
{
  "id": "uuid-generado",
  "accountId": "acc-123456",
  "type": "CREDIT",
  "amount": 1500.00,
  "currency": "MXN",
  "description": "Transferencia recibida",
  "status": "EXECUTED",
  "providerTransactionId": "txn-789",
  "balanceAfter": 5500.00,
  "createdAt": "2025-03-15T10:30:00Z"
}
```

- Los 10 campos de FR-09 siempre están presentes.
- `providerTransactionId` y `balanceAfter` son `null` salvo en `EXECUTED`.
- `failureCode` solo aparece si `status ≠ EXECUTED`. `failureMessage` aparece en `FAILED` y `UNKNOWN`, y en `REJECTED` si el proveedor envió `message` (extensión E-02).
- `amount` y `balanceAfter` se escriben siempre con 2 decimales.

### 5.2 `GET /transactions`

| Query param | Default | Regla |
|---|---|---|
| `accountId` | — | Igualdad exacta; mismo formato que en `POST` (presente pero vacío → 400). |
| `status` | — | `EXECUTED`, `REJECTED`, `FAILED` o `UNKNOWN`. |
| `type` | — | `CREDIT` o `DEBIT`. |
| `page` | 1 | ≥ 1 y `page × limit ≤ 10 000`. |
| `limit` | 20 | 1–100. |

- Orden: `createdAt DESC, id DESC`.
- Respuesta: `{ "data": [Transaction], "page": 1, "limit": 20, "hasNext": true }`. No se calcula el total: `hasNext` sale de pedir `limit + 1` filas.
- Un parámetro conocido inválido o repetido es un 400 (nunca un 500). Los parámetros desconocidos se ignoran, y los nombres distinguen mayúsculas: `?account_id=` no filtra.

**Profundidad y tiempo acotados (extensión E-08).** `OFFSET` lee y descarta cada fila que salta, y la consulta ocupa una conexión del pool que también necesita el `INSERT` de un `POST` ya ejecutado (§6.4). Por eso:

- Solo se pueden recorrer las primeras **10 000** filas de cada listado. Con `limit=100`, hasta `page=100`; con el `limit` por defecto, hasta `page=500`. Una página más profunda es un 400 sobre `page`. La cota se comprueba con división entera, así que un `page` enorme no desborda el cálculo del `OFFSET`.
- La cota sale de medir con `EXPLAIN ANALYZE` sobre 1 M de filas: en la página más profunda permitida, las consultas que recorren el índice tardan ≤ 25 ms. Sin cota, la última página tardaba 750–860 ms y seguía creciendo con la tabla.
- Cada consulta tiene un **timeout de 2 s**. Al vencer, pgx cancela la sentencia en PostgreSQL, libera la conexión y se responde **503 `QUERY_TIMEOUT`**. Reintentar es seguro: un `GET` no cambia nada.

### 5.3 Proveedor externo

Contrato del reto, sin modificaciones: `POST /provider/v1/execute`.

- **Request:** `{ "accountId", "type", "amount", "currency" }`.
- **Éxito (HTTP 200):** `{ "transactionId": "txn-789", "status": "APPROVED", "balance": 5500.00, "executedAt": "2025-03-15T10:30:00Z" }`.
- **Fallo (HTTP 4xx–5xx):** `{ "status": "REJECTED", "code": "INSUFFICIENT_FUNDS", "message": "The account does not have enough balance to complete the transaction" }`.

La lectura es **tolerante**: se ignoran campos desconocidos, no se exige `Content-Type` y el cuerpo se lee hasta 64 KiB. Los montos se parsean como `Money`, nunca con `float64`. El `code` del proveedor es un string opaco: se guarda tal cual.

## 6. Estados y cómo se interpreta la respuesta del proveedor

### 6.1 Semántica de los estados

| Estado | Significado | ¿Se movió dinero? | HTTP | `failureCode` |
|---|---|---|---|---|
| `EXECUTED` | El proveedor **confirmó** la aprobación. | Sí | 201 | — |
| `REJECTED` | El proveedor **confirmó** el rechazo (4xx o 5xx con cuerpo `REJECTED` válido). | No | 201 | `code` del proveedor |
| `FAILED` | La petición **no llegó** al proveedor: no se pudo conectar tras el reintento seguro, o el circuit breaker estaba abierto. | No (seguro) | 503 | `PROVIDER_UNAVAILABLE` |
| `UNKNOWN` | **No se puede saber** si el proveedor ejecutó: timeout con la conexión ya abierta, corte, respuesta inválida o contradictoria. | Desconocido | 504 / 502 | `PROVIDER_TIMEOUT` / `PROVIDER_INVALID_RESPONSE` |

- Los cuatro se persisten y son finales: el servicio no cambia el estado de una transacción guardada.
- **Ningún `UNKNOWN` se reintenta automáticamente**; se concilia con `GET /transactions?status=UNKNOWN`.
- Un `FAILED` se puede reintentar sin riesgo de duplicar.
- `FAILED` y `UNKNOWN` son extensiones sobre el reto (E-01).

### 6.2 Cuerpo válido

- **Aprobación válida:** `status == "APPROVED"`, `transactionId` string no vacío y sin caracteres de control, y `balance` número JSON exacto en centavos y representable en `int64` (puede ser negativo). A diferencia de `amount`, se acepta exponente (`1.0E7`, con `|exp| ≤ 30`): un proveedor que serializa `double` lo produce, y rechazar una aprobación confirmada por su notación la dejaría en `UNKNOWN`. `executedAt` se guarda si viene en RFC 3339; si falta o es inválido, se guarda `null` y se loguea `WARN`, sin cambiar el resultado.
- **Rechazo válido:** `status == "REJECTED"` y `code` string no vacío y sin caracteres de control. `message` es opcional; si trae NUL se descarta con `WARN` y el rechazo sigue siendo `REJECTED`.
- **Cuerpo inválido:** cualquier otra cosa. JSON malformado o vacío, más de 64 KiB, UTF-8 inválido, tipos incorrectos o `status` desconocido.

Así, todo texto que llega a la fila se puede guardar en PostgreSQL. El dominio lo vuelve a comprobar como defensa en profundidad.

### 6.3 Matriz completa

| # | Situación | Estado | `failureCode` | HTTP al cliente | ¿Fallo para el breaker? |
|---|---|---|---|---|---|
| P-01 | 2xx + aprobación válida | `EXECUTED` | — | 201 | No |
| P-02 | 2xx + `APPROVED` incompleto o inválido (sin `transactionId`, con caracteres de control, `balance` inválido) | `UNKNOWN` | `PROVIDER_INVALID_RESPONSE` | 502 | Sí |
| P-03 | 2xx + `REJECTED` (contradicción) | `UNKNOWN` | `PROVIDER_INVALID_RESPONSE` | 502 | Sí |
| P-04 | 2xx + cuerpo inválido o `status` desconocido | `UNKNOWN` | `PROVIDER_INVALID_RESPONSE` | 502 | Sí |
| P-05 | 4xx + rechazo válido | `REJECTED` | `code` del proveedor | 201 | No |
| P-06 | 5xx + rechazo válido | `REJECTED` | `code` del proveedor | 201 | Sí |
| P-07 | 4xx/5xx + `APPROVED` (contradicción) | `UNKNOWN` | `PROVIDER_INVALID_RESPONSE` | 502 | 4xx no; 5xx sí |
| P-08 | 4xx/5xx + cuerpo inválido (HTML, vacío, `status` desconocido) | `UNKNOWN` | `PROVIDER_INVALID_RESPONSE` | 502 | 4xx no; 5xx sí |
| P-09 | 1xx/3xx (las redirecciones **no se siguen**) | `UNKNOWN` | `PROVIDER_INVALID_RESPONSE` | 502 | Sí |
| P-10 | Timeout con la conexión ya establecida | `UNKNOWN` | `PROVIDER_TIMEOUT` | 504 | Sí |
| P-11 | Corte de conexión tras establecerla (reset, EOF) | `UNKNOWN` | `PROVIDER_INVALID_RESPONSE` | 502 | Sí |
| P-12 | No se pudo conectar (rechazada, DNS, timeout al conectar) tras el reintento | `FAILED` | `PROVIDER_UNAVAILABLE` | 503 | Sí |
| P-13 | Circuit breaker abierto, o half-open sin cupo (no se llama) | `FAILED` | `PROVIDER_UNAVAILABLE` | 503 + `Retry-After` (30 s abierto; 1 s en half-open sin cupo) | — |

**Orden de clasificación de errores de red:**

1. Error al **establecer la conexión** (incluido su timeout) → P-12, el único que se reintenta. Un fallo TLS **no** entra aquí: la petición puede haberse escrito ya, así que es P-10 o P-11.
2. **Timeout** → P-10.
3. Cualquier otro error de transporte → P-11.

El orden importa: un timeout *al conectar* es "seguro que no salió" (`FAILED`), no "incierto" (`UNKNOWN`).

**Notas:**

- **Por qué un 5xx con `REJECTED` es definitivo (P-06):** el reto define la respuesta fallida como `REJECTED` en 4xx–5xx, así que un cuerpo que cumple el contrato es una confirmación explícita. Tampoco se reintenta. Un 5xx **sin** cuerpo válido sí es incierto (P-08).
- **Breaker:** envuelve la llamada completa, incluido el reintento de conexión, así que cada transacción cuenta como un solo éxito o fallo.
- **Logs:** en P-02, si se pudo leer un `transactionId` del proveedor, se loguea en `ERROR` junto al `transaction_id` para conciliar.

### 6.4 Falla la persistencia tras determinar el estado

Si el `INSERT` falla (incluidos sus reintentos), se responde **500** con `code: PERSISTENCE_FAILED`. Este error **prevalece** sobre 502/503/504. El cuerpo incluye `transactionId`, `transactionStatus` (el estado determinado y no guardado) y `providerTransactionId` (solo si era `EXECUTED`).

El `detail` depende del estado:

| `transactionStatus` | `detail` |
|---|---|
| `EXECUTED` | `The provider confirmed the execution, but the transaction could not be recorded locally. Do not retry it; it will be reconciled using transactionId and providerTransactionId.` |
| `UNKNOWN` | `The transaction could not be recorded locally and the provider may have executed it. Do not retry it automatically; it requires reconciliation using transactionId.` |
| `REJECTED` / `FAILED` | `The provider did not execute the transaction, but its result could not be recorded locally.` |

Siempre se loguea en `ERROR` con `transaction_id`, `account_id`, `transaction_status` y `provider_transaction_id`. Este último se loguea aunque el estado sea `UNKNOWN` (P-02), si el proveedor devolvió uno.

## 7. Escenarios de aceptación

Cada escenario tiene al menos un test o subtest con su ID en el nombre (por ejemplo, `go test ./... -run S04`).

| # | Escenario | Resultado esperado | ¿Proveedor? | ¿Persiste? | Ref. |
|---|---|---|---|---|---|
| S-01 | Crédito aprobado (CREDIT 1500.00 MXN) | 201 `EXECUTED` con `providerTransactionId` y `balanceAfter` | Sí | Sí | P-01 |
| S-02 | Fondos insuficientes (422 `REJECTED`) | 201 `REJECTED`, `failureCode=INSUFFICIENT_FUNDS`, `balanceAfter=null` | Sí | Sí | P-05 |
| S-03 | 500 con cuerpo `REJECTED` | 201 `REJECTED` | Sí | Sí | P-06 |
| S-04 | Timeout (el mock aprueba a los 10 s) | 504 con `transactionId`; fila `UNKNOWN/PROVIDER_TIMEOUT`; **sin reintento** | 1 vez | Sí | P-10 |
| S-05 | Proveedor inalcanzable | Reintento (máx. 1) → 503; fila `FAILED` | Solo intentos de conexión | Sí | P-12 |
| S-06 | Breaker abierto | 503 inmediato + `Retry-After`; fila `FAILED` | **No** | Sí | P-13 |
| S-07 | 200 con JSON roto | 502; fila `UNKNOWN/PROVIDER_INVALID_RESPONSE` | 1 vez | Sí | P-04 |
| S-08 | Frontera del mínimo | 1.00, 0.99 y 0 → 422; 1.01 → 201 | No (si 422) | No (si 422) | FR-03 |
| S-09 | Frontera del límite DEBIT | DEBIT 10,000.00 → 201; 10,000.01 → 422; CREDIT 10,000,000.00 → 201 | No (si 422) | No (si 422) | FR-04 |
| S-10 | Moneda no soportada (`USD`, `mxn`, `EUR`) | 422 `UNSUPPORTED_CURRENCY` | No | No | FR-05 |
| S-11 | Varias violaciones (0.50 + `USD`) | 422 con **2** errores | No | No | FR-06 |
| S-12 | Request inválido (JSON roto, campo faltante, `type=TRANSFER`, amount string, `10.000`, espacios o control en `accountId`, NUL en `description`, UTF-8 inválido) | 400 `INVALID_REQUEST` con `field` | No | No | FR-01 |
| S-13 | Falla el `INSERT` tras `APPROVED` | Reintentos con el mismo `id`; luego 500 `PERSISTENCE_FAILED` con `transactionStatus=EXECUTED` y `providerTransactionId` | Sí | No | §6.4 |
| S-14 | Filtros combinados (`accountId`, `status` incluido `UNKNOWN`, `type`) | Solo coincidencias, ordenadas | — | — | FR-10 |
| S-15 | Paginación (25 filas, `limit=10`) | Página 1: 10 + `hasNext=true`; página 3: 5 + `hasNext=false`; sin solapes | — | — | FR-10 |
| S-16 | Parámetros inválidos (`limit=0`, `limit=101`, `page=0`, `status=FOO`, `accountId=`, `page=101&limit=100`, `page=9223372036854775807`) | 400, nunca 500 | — | — | FR-10 |
| S-17 | Payload al proveedor con `description` | Exactamente `accountId, type, amount, currency` | Sí | Sí | FR-07 |
| S-18 | Orden del flujo ante una violación | El fake del proveedor registra 0 llamadas | No | No | FR-02, FR-06 |
| S-19 | Contradicciones (200 + `REJECTED`; 422 + `APPROVED`; 500 + `APPROVED`) | 502; fila `UNKNOWN`; sin reintento | 1 vez | Sí | P-03, P-07 |
| S-20 | Aprobación incompleta (sin `transactionId`, o `balance` con 3 decimales) | 502; fila `UNKNOWN` | 1 vez | Sí | P-02 |
| S-21 | El proveedor cierra la conexión sin responder | 502; fila `UNKNOWN`; sin reintento | 1 vez | Sí | P-11 |
| S-22 | Timeout al conectar | Reintento (máx. 1) → 503 (no 504); fila `FAILED` | Solo intentos de conexión | Sí | P-12 |
| S-23 | El proveedor responde 302 | No se sigue (1 sola petición); 502; fila `UNKNOWN` | 1 vez | Sí | P-09 |
| S-24 | Falla el `INSERT` tras un timeout | 500 `PERSISTENCE_FAILED`, `transactionStatus=UNKNOWN`, `detail` de posible ejecución | Sí | No | §6.4 |
| S-25 | `SIGTERM` durante la llamada al proveedor | El request termina y la fila se persiste; después se cierra el pool | Sí | Sí | NFR-04 |

## 8. Modelo de errores

Todos los errores son **RFC 9457** (`application/problem+json`):

```json
{
  "type": "/problems/business-rule-violation",
  "title": "Business rule violation",
  "status": 422,
  "detail": "The transaction does not satisfy one or more business rules.",
  "errors": [
    { "code": "AMOUNT_BELOW_MINIMUM", "field": "amount", "message": "amount must be greater than 1.00" },
    { "code": "UNSUPPORTED_CURRENCY", "field": "currency", "message": "only MXN is supported" }
  ]
}
```

| HTTP | `type` | Extras | ¿Se persiste? |
|---|---|---|---|
| 400 | `/problems/invalid-request` | `errors[]` con código `INVALID_REQUEST` | No |
| 422 | `/problems/business-rule-violation` | `errors[]` con los códigos de §4 | No |
| 502 | `/problems/provider-invalid-response` | `code`, `transactionId`, `transaction` | Sí, `UNKNOWN` |
| 503 | `/problems/provider-unavailable` | `code`, `transactionId`, `transaction` (+ `Retry-After` si el breaker está abierto) | Sí, `FAILED` |
| 504 | `/problems/provider-timeout` | `code`, `transactionId`, `transaction` | Sí, `UNKNOWN` |
| 500 | `/problems/persistence-failed` | `code`, `transactionId`, `transactionStatus`, `providerTransactionId` (§6.4) | No |
| 503 | `/problems/query-timeout` | `code: QUERY_TIMEOUT` (solo `GET`) | — |
| 500 | `/problems/internal-error` | Nada más: nunca se filtran detalles internos | — |

En 502/503/504, `transaction` es la transacción persistida con su estado (`UNKNOWN` o `FAILED`): el reto pide retornar la transacción creada con su estado, y el código HTTP sigue indicando si reintentar es seguro.

Todas las respuestas, incluidas las de error y las sondas, llevan la cabecera `X-Request-Id` (E-07).

## 9. Extensiones sobre el reto

| ID | Extensión | Motivo |
|---|---|---|
| E-01 | Estados `FAILED` y `UNKNOWN`, además de `EXECUTED` y `REJECTED`. | Distinguir "seguro que no se ejecutó" de "no se sabe si se ejecutó". |
| E-02 | Campos opcionales `failureCode` y `failureMessage` en la respuesta. | Reflejar el `code` y el `message` del proveedor en la transacción persistida. |
| E-03 | Errores RFC 9457 con `errors[]`; `code`, `transactionId` y la `transaction` persistida (mismos campos que un 201) en los errores del proveedor; `transactionStatus` y `providerTransactionId` en `PERSISTENCE_FAILED`. | "Error descriptivo al cliente" y evitar reintentos que dupliquen dinero. |
| E-04 | `GET /healthz` (liveness) y `GET /readyz` (readiness, consulta la base). | Operación en Kubernetes. |
| E-05 | Respuesta paginada `{data, page, limit, hasNext}`. | Paginar sin `COUNT(*)`. |
| E-06 | Timeouts, clasificación de errores, reintento seguro y circuit breaker. | "Plus" explícito del reto. |
| E-07 | Cabecera `X-Request-Id` en todas las respuestas: se reutiliza la del cliente si es segura (1–128 caracteres `[A-Za-z0-9._-]`) o se genera una. | Correlacionar un request con sus logs. |
| E-08 | `page × limit ≤ 10 000` y timeout de 2 s por consulta de `GET /transactions` (503 `QUERY_TIMEOUT`). | Que los listados profundos no ocupen el pool que necesita el `INSERT` de un `POST` ya ejecutado. |
