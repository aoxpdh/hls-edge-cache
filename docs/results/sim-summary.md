| Zipf s | Cache | Policy | Startup-object hits | No startup miss | Byte hits | Origin MB/session | Modelled delay mean | > 500 ms |
| ---: | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 0.8 | 32 MiB | lru | 9.9% | 10.2% | 5.4% | 9.1 MB | 590.1 ms | 89.8% |
| 0.8 | 32 MiB | startup-reserved | 12.5% | 9.0% | 5.8% | 9.1 MB | 558.1 ms | 83.0% |
| 0.8 | 32 MiB | startup+init-reserved | 16.5% | 16.8% | 5.8% | 9.1 MB | 545.9 ms | 83.1% |
| 0.8 | 32 MiB | aging-lfu | 27.7% | 28.2% | 12.9% | 8.4 MB | 470.7 ms | 71.6% |
| 1 | 16 MiB | lru | 8.9% | 9.1% | 4.8% | 9.1 MB | 597.0 ms | 90.9% |
| 1 | 16 MiB | startup-reserved | 11.2% | 7.8% | 5.1% | 9.1 MB | 570.3 ms | 85.2% |
| 1 | 16 MiB | startup+init-reserved | 14.2% | 14.4% | 5.1% | 9.1 MB | 560.4 ms | 85.2% |
| 1 | 16 MiB | aging-lfu | 29.9% | 30.3% | 11.5% | 8.5 MB | 456.6 ms | 69.5% |
| 1 | 32 MiB | lru | 16.9% | 17.3% | 9.5% | 8.7 MB | 542.8 ms | 82.6% |
| 1 | 32 MiB | startup-reserved | 20.9% | 15.5% | 9.9% | 8.7 MB | 494.7 ms | 72.3% |
| 1 | 32 MiB | startup+init-reserved | 27.0% | 27.4% | 9.9% | 8.7 MB | 475.9 ms | 72.4% |
| 1 | 32 MiB | aging-lfu | 36.8% | 37.3% | 20.1% | 7.7 MB | 410.9 ms | 62.5% |
| 1 | 64 MiB | lru | 29.0% | 29.6% | 17.8% | 7.9 MB | 462.6 ms | 70.4% |
| 1 | 64 MiB | startup-reserved | 34.6% | 26.9% | 18.0% | 7.9 MB | 395.2 ms | 56.0% |
| 1 | 64 MiB | startup+init-reserved | 43.3% | 43.9% | 18.0% | 7.9 MB | 368.3 ms | 56.0% |
| 1 | 64 MiB | aging-lfu | 46.1% | 46.7% | 30.9% | 6.6 MB | 349.5 ms | 53.2% |
| 1.2 | 32 MiB | lru | 26.9% | 27.5% | 16.0% | 8.1 MB | 476.0 ms | 72.4% |
| 1.2 | 32 MiB | startup-reserved | 32.4% | 24.9% | 16.3% | 8.0 MB | 410.4 ms | 58.4% |
| 1.2 | 32 MiB | startup+init-reserved | 40.8% | 41.3% | 16.3% | 8.0 MB | 384.5 ms | 58.5% |
| 1.2 | 32 MiB | aging-lfu | 43.8% | 44.1% | 28.2% | 6.9 MB | 364.9 ms | 55.4% |
