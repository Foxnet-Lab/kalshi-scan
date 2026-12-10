#ifndef HH_HNSW_SHIM_H
#define HH_HNSW_SHIM_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

void* hh_hnsw_new(int dim, size_t max_elements, int m, int ef_construction);
int hh_hnsw_add(void* index, const float* vector, size_t label);
int hh_hnsw_search(void* index, const float* vector, int k, int ef,
                   unsigned long long* labels, float* scores);
size_t hh_hnsw_size(void* index);
void hh_hnsw_free(void* index);

#ifdef __cplusplus
}
#endif

#endif
