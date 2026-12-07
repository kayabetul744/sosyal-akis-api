# Sosyal Akış API

Takip edilen kişilerin gönderilerini sunan akış servisi. **Go, Redis, PostgreSQL.**

Sosyal ağların en çok okunan ekranı ana sayfadır. Bu proje tek bir soruya odaklanır: *Akış her istekte veritabanını yormadan nasıl hızlı ve doğru gelir?*

![Swagger ekranı](docs/swagger.png)

## Çalıştırma

```bash
docker compose up --build
```

API `http://localhost:8080`, Swagger ekranı `http://localhost:8080/docs` adresindedir.

```bash
docker compose run --rm test     # gerçek PostgreSQL ve Redis üzerinde testler
docker compose run --rm newman   # Postman koleksiyonu
docker compose run --rm bench    # ölçüm (örnek veri yükler, mevcut veriyi siler)
```

## Nasıl çalışır?

```mermaid
flowchart LR
  Y[Gönderi yayınlanır] --> P[(PostgreSQL)]
  P --> K{Takipçi > 1000?}
  K -- hayır --> D[Takipçilerin akışına dağıtılır]
  K -- evet --> O[Yazarın giden kutusuna bir kez yazılır]
  D --> R[(Redis)]
  O --> R
  R --> A[Okurken akış + giden kutuları birleştirilir]
```

| Katman | Klasör | Görevi |
|---|---|---|
| Sunum | `internal/httpapi` | HTTP, JSON, durum kodları |
| İş kuralı | `internal/service` | Dağıtım, ısıtma, yedek yol |
| Sözleşme | `internal/domain` | Türler ve arayüzler; dış paket içermez |
| Veri | `internal/postgres`, `internal/rediscache` | Arayüzlerin uygulamaları |

## Kararlar

- **Karma dağıtım.** Gönderi takipçilerin akışına yazılırken dağıtılır; okuma hızlanır. Çok takipçili yazarda binlerce yazma yerine tek yazma yapılır, birleştirme okumaya bırakılır.
- **PostgreSQL tek doğru kaynaktır.** Redis silinirse ya da kapanırsa akış veritabanından gelir (`X-Cache: BYPASS`).
- **İmleçli sayfalama.** `OFFSET` yerine son görülen kimlikten devam edilir; araya yeni gönderi girse de kayıt atlanmaz ya da tekrarlanmaz.
- **Isıtma yarışı.** Akış kurulurken yayınlanan gönderi "akış henüz yok" diye dağıtılmayabilir. Yazmadan sonra en yeni gönderiler bir kez daha okunur.
- **Aynı anda gelen istekler.** Soğuk bir akışı isteyen eşzamanlı istekler tek kurulumu paylaşır (`singleflight`).
- **Boş akış da önbelleklenir.** Kimseyi takip etmeyen kullanıcı her seferinde veritabanına gitmez.

## Ölçüm

5.000 kullanıcı, 500.000 takip, 500.000 gönderi. 20.000 istek, 50 eşzamanlı istemci, sayfa başına 20 gönderi.

| Okuma yolu | istek/sn | p50 | p95 | p99 |
|---|---:|---:|---:|---:|
| PostgreSQL (önbelleksiz) | 9.392 | 5,2 ms | 6,5 ms | 8,3 ms |
| Redis (ısınmış akış) | 30.849 | 1,3 ms | 3,4 ms | 5,3 ms |

İstemci, servis ve veritabanları aynı dizüstü bilgisayarda (Docker, 10 çekirdek) çalıştı; sayılar üretim kapasitesi değil, iki yolun karşılaştırmasıdır. SQL yolu da indekslidir.

![Redis'teki akış](docs/redis.png)

## Sınırlar

- Kimlik doğrulama yoktur. `X-User-ID` başlığını öndeki geçit ekler: [api-gecidi](https://github.com/kayabetul744/api-gecidi).
- Dağıtım istek içinde yapılır. Trafik büyüdüğünde kuyruğa alınmalıdır: [bildirim-kuyrugu](https://github.com/kayabetul744/bildirim-kuyrugu) aynı yaklaşımı gösterir.
