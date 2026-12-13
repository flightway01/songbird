export function clamp(x, lo, hi) {
  if (x < lo) {
    return lo;
  }
  return x > hi ? hi : x;
}

export function sum(xs) {
  let t = 0;
  for (const x of xs) t += x;
  return t;
}

export function mean(xs) {
  if (xs.length === 0) {
    return 0;
  }
  return sum(xs) / xs.length;
}

export function largest(xs) {
  let m = -Infinity;
  for (const x of xs) if (x > m) m = x;
  return m;
}

export function smallest(xs) {
  let m = Infinity;
  for (const x of xs) if (x < m) m = x;
  return m;
}

export function magnitude(x) {
  if (x < 0) {
    return -x;
  }
  return x;
}
