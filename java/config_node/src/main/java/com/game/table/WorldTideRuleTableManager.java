
package com.game.table;

import com.google.protobuf.util.JsonFormat;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ThreadLocalRandom;
import java.util.function.Predicate;

/**
 * Auto-generated config manager for WorldTideRule.
 * DO NOT EDIT — regenerate from Excel via Data Table Exporter.
 */
public class WorldTideRuleTableManager {

    private static final WorldTideRuleTableManager INSTANCE = new WorldTideRuleTableManager();

    /**
     * Internal snapshot holding all parsed data and indices.
     * load() builds a new snapshot and swaps it in, replacing the old one.
     */
    private static class Snapshot {
        final WorldTideRuleTableData data;
        final Map<Integer, WorldTideRuleTable> kvData;



        final Map<Integer, List<WorldTideRuleTable>> idxSceneIds;



        Snapshot(WorldTideRuleTableData data,
                 Map<Integer, WorldTideRuleTable> kvData,
                 Map<Integer, List<WorldTideRuleTable>> idxSceneIds) {
            this.data = data;
            this.kvData = kvData;
            this.idxSceneIds = idxSceneIds;
        }
    }

    private Snapshot snapshot = new Snapshot(
            WorldTideRuleTableData.getDefaultInstance(),
            Collections.emptyMap(),
            Collections.emptyMap()
    );

    public static WorldTideRuleTableManager getInstance() {
        return INSTANCE;
    }

    public void load(String configDir, boolean useBinary) throws Exception {
        WorldTideRuleTableData.Builder builder = WorldTideRuleTableData.newBuilder();
        if (useBinary) {
            byte[] raw = Files.readAllBytes(Path.of(configDir, "worldtiderule.pb"));
            builder.mergeFrom(raw);
        } else {
            String json = Files.readString(Path.of(configDir, "worldtiderule.json"));
            JsonFormat.parser().ignoringUnknownFields().merge(json, builder);
        }
        WorldTideRuleTableData data = builder.build();

        Map<Integer, WorldTideRuleTable> kvData = new HashMap<>(data.getDataCount());
        Map<Integer, List<WorldTideRuleTable>> idxSceneIds = new HashMap<>();

        for (WorldTideRuleTable row : data.getDataList()) {
            kvData.put(row.getId(), row);
            for (Integer elem : row.getSceneIdsList()) {
                idxSceneIds.computeIfAbsent(elem, k -> new ArrayList<>()).add(row);
            }
        }

        this.snapshot = new Snapshot(data, kvData, idxSceneIds);
    }

    public WorldTideRuleTableData findAll() {
        return snapshot.data;
    }

    /** 热更契约：返回的对象属于当前快照，调用方**只存 id**，不要长期持有引用。 */
    public WorldTideRuleTable findById(int id) {
        return snapshot.kvData.get(id);
    }

    public Map<Integer, WorldTideRuleTable> getKvData() {
        return Collections.unmodifiableMap(snapshot.kvData);
    }





    public List<WorldTideRuleTable> findBySceneIdsIndex(int key) {
        return snapshot.idxSceneIds.getOrDefault(key, Collections.emptyList());
    }





    // FK: scene_ids → BaseScene.id


    // ---- Exists ----

    public boolean exists(int id) {
        return snapshot.kvData.containsKey(id);
    }



    // ---- Count ----

    public int count() {
        return snapshot.kvData.size();
    }



    public int countBySceneIdsIndex(int key) {
        return snapshot.idxSceneIds.getOrDefault(key, Collections.emptyList()).size();
    }



    // ---- FindByIds (IN) ----

    public List<WorldTideRuleTable> findByIds(List<Integer> ids) {
        Snapshot snap = this.snapshot;
        List<WorldTideRuleTable> result = new ArrayList<>(ids.size());
        for (int id : ids) {
            WorldTideRuleTable row = snap.kvData.get(id);
            if (row != null) { result.add(row); }
        }
        return result;
    }

    // ---- RandOne ----

    public WorldTideRuleTable randOne() {
        Snapshot snap = this.snapshot;
        if (snap.data == null || snap.data.getDataCount() == 0) return null;
        int idx = ThreadLocalRandom.current().nextInt(snap.data.getDataCount());
        return snap.data.getData(idx);
    }

    // ---- Where / First ----

    public List<WorldTideRuleTable> where(Predicate<WorldTideRuleTable> pred) {
        Snapshot snap = this.snapshot;
        List<WorldTideRuleTable> result = new ArrayList<>();
        for (WorldTideRuleTable row : snap.data.getDataList()) {
            if (pred.test(row)) { result.add(row); }
        }
        return result;
    }

    public WorldTideRuleTable first(Predicate<WorldTideRuleTable> pred) {
        Snapshot snap = this.snapshot;
        for (WorldTideRuleTable row : snap.data.getDataList()) {
            if (pred.test(row)) { return row; }
        }
        return null;
    }
}