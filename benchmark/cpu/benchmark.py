import time
import os
import math

duration = int(os.environ.get("BENCHMARK_DURATION", "60"))

print(f"CPU benchmark starting")
print(f"Duration target: {duration}s")

start = time.time()

iterations = 0
value = 0.0

while time.time() - start < duration:
    for i in range(100000):
        value += math.sqrt(i + 1) * math.sin(i)
    iterations += 100000

elapsed = time.time() - start

print(f"CPU benchmark completed")
print(f"Iterations: {iterations}")
print(f"Elapsed seconds: {elapsed:.2f}")
print(f"BENCHMARK_TIME_SECONDS={elapsed:.2f}")