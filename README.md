# Transaction Execution API

API REST en Go que ejecuta transacciones financieras (`CREDIT` / `DEBIT`) contra un proveedor externo, guarda el resultado en PostgreSQL y permite consultarlo con filtros y paginación.

| Documento | Para qué |
|---|---|
| Este README | Qué hace, cómo ejecutarlo, decisiones principales y límites |
| [`docs/spec.md`](docs/spec.md) | Comportamiento exacto: estados, matriz del proveedor, escenarios, errores |
| [`docs/technical-decisions.md`](docs/technical-decisions.md) | Por qué se tomó cada decisión y qué cuesta |
| [`api/openapi.yaml`](api/openapi.yaml) | Contrato HTTP (OpenAPI 3.1) |

## Contenido

1. [Qué hace](#1-qué-hace)
2. [Quickstart](#2-quickstart)
3. [Ejemplos de uso](#3-ejemplos-de-uso)
4. [Cómo funciona](#4-cómo-funciona)
5. [Arquitectura](#5-arquitectura)
6. [Reglas de negocio](#6-reglas-de-negocio)
7. [Decisiones técnicas](#7-decisiones-técnicas)
8. [Testing](#8-testing)
9. [Escalabilidad y rendimiento](#9-escalabilidad-y-rendimiento)
10. [Limitaciones y siguientes pasos](#10-limitaciones-y-siguientes-pasos)
11. [Uso de IA](#11-uso-de-ia)

---

## 1. Qué hace

El dinero lo mueve un **proveedor externo**, que gestiona saldos y bloqueos. Este servicio decide si la operación se puede enviar, la envía, deja constancia del resultado y lo expone:

- `POST /transactions`: valida el formato, aplica las reglas de negocio **antes** de llamar al proveedor, lo llama con solo 4 campos (`accountId`, `type`, `amount`, `currency`) y persiste el resultado, incluido el saldo (`balanceAfter`).
- `GET /transactions`: lista lo guardado, con filtros `accountId`, `status`, `type` y paginación `page` / `limit`.

La parte difícil no es el caso feliz, sino la red: un timeout no dice si el dinero se movió. El servicio lo registra **sin adivinar** y **sin arriesgarse a moverlo dos veces** (ver [§4](#4-cómo-funciona)).

El proveedor es un mock de **WireMock** que reproduce el contrato del reto, sin endpoints, campos ni código adicionales.

**Fuera de alcance:** gestión de cuentas y saldos (es del proveedor), autenticación, `Idempotency-Key` propia, conciliación automática y multi-moneda.

---

## 2. Quickstart

**Requisitos:** Docker con Compose v2 y `curl`. Para desarrollo y tests: Go 1.26+ y `make`.

```bash
git clone https://github.com/rafaelguzmandev/transaction-execution-api.git
cd transaction-execution-api
docker compose up --build -d --wait    # o: make up
```

`--wait` vuelve cuando los tres servicios están sanos; la API aplica las migraciones al arrancar.

| Servicio | URL local | Qué es |
|---|---|---|
| `api` | http://localhost:8080 | Este servicio |
| `wiremock` | http://localhost:8081 | Mock del proveedor |
| `postgres` | `localhost:5433` | Base `transactions`, usuario y contraseña `app` / `app` (solo desarrollo) |

```bash
curl -i http://localhost:8080/readyz    # 200: la API responde y llega a PostgreSQL
curl -i http://localhost:8080/healthz   # 200: el proceso está vivo
docker compose down -v                  # apagar y borrar el volumen (o: make down)
```

---

## 3. Ejemplos de uso

Salidas reales contra el compose, formateadas. `id`, `createdAt` y `transactionId` cambian en cada llamada; `txn-789` y `5500.00` son fijos porque el mock responde con el ejemplo del reto.

El mock elige su respuesta según el `accountId`:

| `accountId` | Responde el proveedor | Resultado en la API |
|---|---|---|
| cualquier otro | 200 `APPROVED` | 201 `EXECUTED` |
| `acc-insufficient-funds` | 422 `REJECTED` / `INSUFFICIENT_FUNDS` | 201 `REJECTED` |
| `acc-provider-error` | 500 `REJECTED` / `INTERNAL_ERROR` | 201 `REJECTED` |
| `acc-timeout` | 200 `APPROVED` tras 10 s | 504 `UNKNOWN` a los 3 s |

### Crédito aprobado

```bash
curl -s -X POST http://localhost:8080/transactions \
  -H 'Content-Type: application/json' \
  -d '{"accountId":"acc-123456","type":"CREDIT","amount":1500.00,"currency":"MXN","description":"Transferencia recibida"}'
```

**201 Created**

```json
{
  "id": "01a22acf-476e-7e20-aa86-d6d6ea507e51",
  "accountId": "acc-123456",
  "type": "CREDIT",
  "amount": 1500.00,
  "currency": "MXN",
  "description": "Transferencia recibida",
  "status": "EXECUTED",
  "providerTransactionId": "txn-789",
  "balanceAfter": 5500.00,
  "createdAt": "2026-11-30T04:55:57.038926Z"
}
```

### Débito rechazado por el proveedor

```bash
curl -s -X POST http://localhost:8080/transactions \
  -H 'Content-Type: application/json' \
  -d '{"accountId":"acc-insufficient-funds","type":"DEBIT","amount":500.00,"currency":"MXN"}'
```

**201 Created**: la transacción quedó registrada; el estado dice que no se ejecutó.

```json
{
  "id": "01a22acf-4792-7814-947b-13ad656abebf",
  "accountId": "acc-insufficient-funds",
  "type": "DEBIT",
  "amount": 500.00,
  "currency": "MXN",
  "description": null,
  "status": "REJECTED",
  "providerTransactionId": null,
  "balanceAfter": null,
  "failureCode": "INSUFFICIENT_FUNDS",
  "failureMessage": "The account does not have enough balance to complete the transaction",
  "createdAt": "2026-11-30T04:55:57.07453Z"
}
```

### Violación de reglas de negocio

```bash
curl -s -X POST http://localhost:8080/transactions \
  -H 'Content-Type: application/json' \
  -d '{"accountId":"acc-123456","type":"CREDIT","amount":1.00,"currency":"USD"}'
```

**422 Unprocessable Entity**: todas las violaciones a la vez; el proveedor no se llamó y no se guardó nada.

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

### Timeout del proveedor

```bash
curl -s -X POST http://localhost:8080/transactions \
  -H 'Content-Type: application/json' \
  -d '{"accountId":"acc-timeout","type":"CREDIT","amount":100.00,"currency":"MXN"}'
```

**504 Gateway Timeout**, a los 3 s. El error incluye la transacción tal como quedó guardada (`UNKNOWN`), y el proveedor recibió una sola petición:

```json
{
  "type": "/problems/provider-timeout",
  "title": "Provider timeout",
  "status": 504,
  "detail": "The provider did not respond in time and may have executed the transaction. Do not retry automatically; it requires reconciliation.",
  "code": "PROVIDER_TIMEOUT",
  "transactionId": "01a22b2d-7940-7187-a9f3-8db07a047618",
  "transaction": {
    "id": "01a22b2d-7940-7187-a9f3-8db07a047618",
    "accountId": "acc-timeout",
    "type": "CREDIT",
    "amount": 100.00,
    "currency": "MXN",
    "description": null,
    "status": "UNKNOWN",
    "providerTransactionId": null,
    "balanceAfter": null,
    "failureCode": "PROVIDER_TIMEOUT",
    "failureMessage": "The provider did not respond in time and may have executed the transaction.",
    "createdAt": "2026-11-30T06:38:50.1761Z"
  }
}
```

### Consulta con filtros

```bash
curl -s 'http://localhost:8080/transactions?accountId=acc-123456&status=EXECUTED&type=CREDIT&page=1&limit=10'
```

**200 OK** con `{"data": [...], "page": 1, "limit": 10, "hasNext": false}`; cada elemento tiene los mismos campos que un 201. Los filtros son opcionales y combinables. El orden es `createdAt DESC, id DESC`. `limit` va de 1 a 100 (por defecto 20) y `page × limit ≤ 10 000`. Lo pendiente de conciliar: `GET /transactions?status=UNKNOWN`.

> **Circuit breaker en demos.** `acc-timeout` y `acc-provider-error` cuentan como fallos del proveedor. Cinco seguidos abren el breaker 30 s para **todas** las cuentas: cualquier `POST` responde 503 `FAILED` con `Retry-After`. Espera 30 s o ejecuta `docker compose restart api`.

---

## 4. Cómo funciona

El flujo es siempre **formato → reglas → proveedor → persistencia → respuesta**:

```mermaid
flowchart TD
    C[Cliente] -->|POST /transactions| V{¿Formato válido?}
    V -- No --> E400[400 · no se guarda nada]
    V -- Sí --> R{¿Cumple las reglas?}
    R -- No --> E422[422 · 0 llamadas al proveedor, nada guardado]
    R -- Sí --> P[Proveedor: 4 campos, timeout 3 s]
    P --> K[Clasificar: EXECUTED · REJECTED · FAILED · UNKNOWN]
    K --> S[(PostgreSQL, INSERT idempotente)]
    S -- OK --> OK[201 · 502 · 503 · 504]
    S -- Falla --> E500[500 PERSISTENCE_FAILED]
```

El reto define dos resultados; aquí hay cuatro, porque "falló" puede significar "seguro que no pasó nada" o "no sé qué pasó":

| Estado | Cuándo | ¿Se movió dinero? | ¿Qué hace el cliente? | HTTP |
|---|---|---|---|---|
| `EXECUTED` | El proveedor confirmó la aprobación | Sí | Nada | 201 |
| `REJECTED` | El proveedor confirmó el rechazo (4xx o 5xx con `REJECTED` válido) | No | Nada | 201 |
| `FAILED` | No se pudo conectar (tras 1 reintento) o el breaker está abierto | No | Puede reintentar | 503 |
| `UNKNOWN` | Timeout tras conectar, respuesta inválida o contradictoria, o corte tras enviar | Quizá | **No reintentar**: conciliar | 504 / 502 |

- **Ante la duda, `UNKNOWN`.** El contrato del proveedor no tiene *idempotency key*: reenviar algo que pudo llegar podría duplicar el movimiento. Por eso solo se reintenta un error al **establecer** la conexión, y un `UNKNOWN` nunca se reintenta. El mock lo hace visible: `acc-timeout` aprueba a los 10 s, cuando el cliente ya dejó de esperar.
- **Si el `INSERT` falla** tras 2 reintentos con la misma clave: 500 `PERSISTENCE_FAILED` con `transactionId` y el estado que no se pudo guardar (`transactionStatus`), y un log `ERROR` para conciliar.
- Cada respuesta posible del proveedor (13 casos, P-01…P-13) está en la [spec §6.3](docs/spec.md#63-matriz-completa).

---

## 5. Arquitectura

Hexagonal ligera: `adapters → application → domain`.

| Paquete | Responsabilidad |
|---|---|
| `cmd/api` | Configuración, cableado, migraciones y apagado ordenado. Sin lógica de negocio. |
| `internal/domain` | `Money` (centavos `int64`), `Transaction` (inmutable) y `Policy` (reglas). Solo importa la stdlib (lo comprueba un test). |
| `internal/application` | Casos de uso `Execute` y `List`, sus interfaces (`ProviderGateway`, `TransactionRepository`, `Clock`, `IDGenerator`) y errores tipados. |
| `internal/adapters/httpapi` | Handlers, decode estricto, middleware y el **único** lugar donde un error se convierte en código HTTP. |
| `internal/adapters/provider` | Cliente del proveedor: timeouts, clasificación P-01…P-13, reintento solo al conectar y circuit breaker. |
| `internal/adapters/postgres` | Repositorio con SQL a mano (`pgx`) y migraciones embebidas (`goose`). |

Otros directorios: `test/e2e`, `deploy/wiremock/mappings` (el mock) y `deploy/perf` (seed y `EXPLAIN`).

---

## 6. Reglas de negocio

Se evalúan antes del proveedor. Si se viola alguna: 0 llamadas al proveedor, nada guardado y 422 con todas las violaciones.

| Regla | Código | Frontera |
|---|---|---|
| Monto mayor a 1.00 | `AMOUNT_BELOW_MINIMUM` | `1.00` se rechaza; `1.01` se acepta |
| `DEBIT` ≤ 10,000.00; `CREDIT` sin límite | `DEBIT_LIMIT_EXCEEDED` | `10000.00` se acepta; `10000.01` se rechaza |
| Solo `MXN` | `UNSUPPORTED_CURRENCY` | Exacto: `mxn` se rechaza |

`amount` es un número JSON con a lo sumo 2 decimales y sin exponente; `10.001`, `"1500.00"` y `1e3` son errores de **formato** (400).

---

## 7. Decisiones técnicas

El razonamiento completo, con alternativas y trade-offs, está en [`docs/technical-decisions.md`](docs/technical-decisions.md).

- **Dinero en centavos `int64`**, parseado desde el texto JSON; nunca `float64`.
- **PostgreSQL con `pgx` y SQL explícito**: registro financiero con ACID, dos índices que cubren las consultas y un camino de escalado conocido. Con dos consultas, un ORM solo escondería el SQL que hay que medir.
- **`REJECTED` es un resultado de negocio (201)**, no un error; los errores técnicos van como `application/problem+json` (RFC 9457).
- **Resiliencia**: 1 s para conectar y 3 s por intento; un único reintento y solo al conectar; circuit breaker (`gobreaker`) en el que los 4xx no cuentan como fallo. `PROVIDER_TIMEOUT` está acotado a 3 s para que el peor caso de un request quepa en el `WriteTimeout` del servidor.
- **Incertidumbre**: el `id` se genera antes de llamar al proveedor, el `INSERT` es idempotente y la llamada y el guardado no se cancelan si el cliente se desconecta.

**Extensiones sobre el reto:** los estados `FAILED` y `UNKNOWN` con `failureCode` / `failureMessage`; errores RFC 9457 (con la transacción persistida en 502/503/504 y el 500 `PERSISTENCE_FAILED`); `/healthz` y `/readyz`; el sobre `{data, page, limit, hasNext}`; `X-Request-Id`; el circuit breaker; y la cota de paginación con timeout de 2 s por consulta (503 `QUERY_TIMEOUT`). Detalle en la [spec §9](docs/spec.md#9-extensiones-sobre-el-reto).

---

## 8. Testing

| Nivel | Comando | Qué cubre | ¿Docker? |
|---|---|---|---|
| Unitarios | `make test` | Dominio con fronteras, casos de uso con fakes a mano, cliente del proveedor con `httptest` (P-01…P-13, body de 4 campos, breaker) y contrato HTTP. Con `-race`. | No |
| Integración | `make test-integration` | Repositorio contra PostgreSQL real (testcontainers) y arranque completo de `cmd/api`. | Sí |
| E2E | `make e2e` | La API del compose contra WireMock: S-01, S-02, S-04 y S-08, contando las llamadas al proveedor en su journal. Proyecto compose aislado (puertos 28080/28081). | Sí |
| Fuzz | `make fuzz` | El parser de `Money`. | No |

`make check` (formato, `go vet`, `golangci-lint`, tests y `govulncheck`) es lo que corre CI. Solo stdlib para probar: el proveedor falso cuenta llamadas y guarda el body; reloj e IDs son fijos. Cada requisito y escenario de la spec aparece en el nombre de algún test (`go test ./... -run FR03 -v`).

**Cobertura** (`make cover`, solo unitarios): `domain` 100 %, `application` 93.7 %, `provider` 96.9 %, `httpapi` 96.1 %, `cmd/api` 68.6 %; **total 82.9 %**. El repositorio de PostgreSQL y el arranque completo se cubren en `make test-integration`.

---

## 9. Escalabilidad y rendimiento

Como orden de magnitud: 5 M transacciones/día son ≈ 58 rps de promedio y ≈ 580 rps en un pico de 10×. Cada `POST` es una llamada al proveedor y un `INSERT`; el cuello de botella esperable es el proveedor.

- **Stateless**: escala con réplicas detrás de un balanceador (el breaker es por réplica).
- **Índices** `(account_id, created_at DESC, id DESC)` y `(created_at DESC, id DESC)`: el `ORDER BY` sale del índice.
- **`pgxpool`** configurable (`DB_MAX_CONNS`, 20).
- **Paginación sin `COUNT(*)`**: se piden `limit + 1` filas; `limit ≤ 100`, profundidad ≤ 10,000 filas y 2 s por consulta.

**Evidencia con 1 M de filas** (`make up && make seed && make explain`; `make seed` hace `TRUNCATE`). Datos sintéticos: 95 % `EXECUTED`, 4 % `REJECTED`, 0.5 % `UNKNOWN`, 0.5 % `FAILED`, 10,000 cuentas, 180 días. PostgreSQL 17 por defecto, en un portátil con WSL2:

| Consulta (`GET /transactions?…`) | Plan | Filas descartadas | Tiempo |
|---|---|---|---|
| `accountId` típica (~70 filas) | Index Scan `idx_tx_account_created` | 0 | 0.237 ms |
| `accountId` más activa (~10 k filas) | Index Scan `idx_tx_account_created` | 0 | 0.218 ms |
| `status=EXECUTED` | Index Scan `idx_tx_created` + Filter | 2 | 0.202 ms |
| `status=UNKNOWN` (0.5 %) | Index Scan `idx_tx_created` + Filter | 4,971 | 27.211 ms |
| Listado general | Index Scan `idx_tx_created` | 0 | 0.051 ms |
| `accountId` + `status` + `type` | Index Scan `idx_tx_account_created` + Filter | 14 | 0.071 ms |
| `status=UNKNOWN&type=CREDIT` (0.2 %) | Index Scan `idx_tx_created` + Filter | 8,258 | 15.601 ms |
| `status=UNKNOWN`, `page=200` | Parallel Seq Scan + Sort | 331,640 × 3 | 38.613 ms |

Las consultas típicas usan el índice en el orden pedido y se detienen en `limit + 1`: menos de 1 ms. El caso caro es un `status` poco frecuente sin `accountId` (decenas de ms). Sin la cota de profundidad, la última página del listado general tardaba 750–860 ms; con ella, ≤ 25 ms.

**Qué no demuestra:** una sola máquina, sin escrituras concurrentes y con datos sintéticos; lo comparable es la forma de los planes. **No se hizo prueba de carga HTTP.**

---

## 10. Limitaciones y siguientes pasos

- **Sin `Idempotency-Key`.** Un `POST` repetido crea otra transacción. Siguiente paso: la cabecera con un índice único, sin reenviarla al proveedor (con ella, `net/http` reenviaría por su cuenta un `POST` cortado; un test fija que hoy no lo hace).
- **Brecha entre proveedor y persistencia.** Si el proveedor ejecuta y el `INSERT` falla también tras sus reintentos, o el proceso muere en ese instante, el dinero se movió y no hay fila. Está mitigada (`INSERT` idempotente, guardado no cancelable, 500 explícito), no cerrada. Cerrarla: guardar `PENDING` **antes** de llamar al proveedor, con *outbox* y un proceso de recuperación.
- **Conciliación manual** de los `UNKNOWN` (`GET /transactions?status=UNKNOWN`); automatizarla requiere que el proveedor ofrezca una consulta por ID.
- **Paginación por `OFFSET`** acotada a 10,000 filas; más allá, *keyset* (cambia el contrato). Un `status` poco frecuente sin `accountId` mejoraría con un índice parcial.
- **Un solo pool** para lecturas y escrituras; sin bulkhead hacia el proveedor.
- **Sin autenticación, rate limiting, métricas ni trazas**: la observabilidad son logs JSON con `request_id`, `transaction_id` y `provider_transaction_id`.
- **Migraciones al arrancar** (`MIGRATE_ON_START=true`) por comodidad; en producción, un job aparte.
- **Escala futura:** particionado mensual por `created_at`, réplicas de lectura y bulkhead hacia el proveedor.

---

## 11. Uso de IA

El objetivo fue evitar comenzar directamente con la implementación. Primero establecí qué debía construir el sistema, cuáles eran sus restricciones y cómo verificar que cada requisito estuviera satisfecho.

### Metodología SDD — especificar antes de implementar

Utilicé Claude para analizar el enunciado y convertirlo en una especificación estructurada. El proceso contempló:

- **Definición de requisitos:** identificación de reglas de negocio, restricciones técnicas, escenarios de aceptación y comportamiento esperado ante errores.
- **Especificación y contratos:** documentación del alcance funcional, los flujos de ejecución, la matriz de respuestas del proveedor externo y el contrato HTTP mediante OpenAPI.
- **Decisiones de arquitectura:** evaluación y registro de decisiones sobre arquitectura hexagonal, persistencia, manejo de dinero, estados de las transacciones, timeouts y políticas de reintentos.
- **Planificación:** descomposición del trabajo en fases y tareas pequeñas, con dependencias y criterios de aceptación para mantener la trazabilidad entre los requisitos y su implementación.

### Implementación — Claude Code como pair programmer

Utilicé Claude Code dentro del repositorio para trabajar de manera incremental, una tarea a la vez. Cada tarea se implementó siguiendo un ciclo TDD:

1. Revisar la especificación, las decisiones aplicables y los criterios de aceptación.
2. Escribir primero las pruebas y comprobar que fallaran.
3. Implementar el comportamiento necesario para hacerlas pasar.
4. Refactorizar y ejecutar las pruebas y verificaciones correspondientes.
5. Revisar los cambios antes de avanzar a la siguiente tarea.

Claude Code participó en la generación del código de producción, pruebas unitarias y de integración, migraciones, infraestructura de desarrollo, configuración de CI, Docker, WireMock, OpenAPI y documentación. También se utilizó para ejecutar los controles de calidad (make check y las pruebas de integración y E2E cuando correspondía), así como para diagnosticar y corregir problemas.

Las herramientas de IA apoyaron el análisis, la generación de código y la revisión, pero no determinaron autónomamente el alcance ni las decisiones finales. La definición de requisitos, selección del stack, decisiones de arquitectura, aceptación de cambios y control del avance estuvieron bajo mi responsabilidad. Claude Code no realizó commits sin mi aprobación explícita.

El resultado es una implementación que revisé y puedo explicar, incluyendo sus decisiones de diseño, comportamiento ante fallos, compromisos técnicos y limitaciones conocidas.

**Autor:** Rafael Guzman
