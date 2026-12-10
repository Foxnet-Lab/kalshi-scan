// Minimal C shim over hnswlib (Apache-2.0) for the HEADHUNTER vector store.
// Inner product space + L2-normalized vectors == cosine similarity.
#include "hnsw_shim.h"

#include "hnswlib/hnswalg.h"
#include "hnswlib/space_ip.h"

#include <new>

struct HHIndex {
    hnswlib::InnerProductSpace* space;
    hnswlib::HierarchicalNSW<float>* index;
};

extern "C" {

void* hh_hnsw_new(int dim, size_t max_elements, int m, int ef_construction) {
    if (dim <= 0 || max_elements == 0) return NULL;
    try {
        HHIndex* h = new HHIndex();
        h->space = new hnswlib::InnerProductSpace(static_cast<size_t>(dim));
        h->index = new hnswlib::HierarchicalNSW<float>(
            h->space, max_elements,
            static_cast<size_t>(m > 0 ? m : 16),
            static_cast<size_t>(ef_construction > 0 ? ef_construction : 200),
            100);
        return h;
    } catch (...) {
        return NULL;
    }
}

int hh_hnsw_add(void* p, const float* vector, size_t label) {
    if (!p || !vector) return 1;
    HHIndex* h = static_cast<HHIndex*>(p);
    try {
        h->index->addPoint(vector, label);
        return 0;
    } catch (...) {
        return 1;
    }
}

int hh_hnsw_search(void* p, const float* vector, int k, int ef,
                   unsigned long long* labels, float* scores) {
    if (!p || !vector || !labels || !scores || k <= 0) return 0;
    HHIndex* h = static_cast<HHIndex*>(p);
    try {
        if (ef > 0) h->index->setEf(static_cast<size_t>(ef));
        auto result = h->index->searchKnnCloserFirst(vector, static_cast<size_t>(k));
        int n = 0;
        for (const auto& item : result) {
            labels[n] = static_cast<unsigned long long>(item.second);
            scores[n] = item.first; // inner product; 1.0 == identical
            ++n;
        }
        return n;
    } catch (...) {
        return 0;
    }
}

size_t hh_hnsw_size(void* p) {
    if (!p) return 0;
    HHIndex* h = static_cast<HHIndex*>(p);
    return h->index->getCurrentElementCount();
}

void hh_hnsw_free(void* p) {
    if (!p) return;
    HHIndex* h = static_cast<HHIndex*>(p);
    delete h->index;
    delete h->space;
    delete h;
}

} // extern "C"
